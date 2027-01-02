# SPDX-License-Identifier: MIT
# Copyright (c) 2026 dnv authors
"""The sizes that must agree across the stack. Pure: no RPC, standard library only.

Rules (all sizes in bytes):

- Cluster CS = 1 MiB (a slice store's, by default; a DN store's cluster is the extent size),
  region RS = 8 MiB (every mirror), alignment A = lcm(CS, RS): every concat member, hence every
  mirror's data size, is a multiple of A, so it is a whole number of clusters and of regions.
- A mirror of data size D keeps its superblocks and saved maps before its data: the data offset
  for n = D / RS regions is roundup(8192 + 4096 * (5 * ceil(n / 32256) + 1), 1 MiB)
  (mirror/module/dnv_mirror_format.c, dnv_data_offset_for(); mirror/design/DESIGN.md 3.1, 3.4):
  1 MiB for any mirror up to 32256 regions. A side (a leg's thick lvol on a DN) holds data offset
  + D, a whole number of MiB (side_size), which the DN agent rounds up to whole extents, its
  store's clusters (pbconv.ext_cnt). The request gives the mirror its data size, which the CN
  agent passes on (dnv_mirror_create "size": D), so the data size never depends on how a DN
  rounded a side.
- The store on a slice's concat has its metadata region exactly on concat member 0 (the metadata
  mirror): bdev_lvol_create_lvstore with md_size = member 0's size (the fork's creation option,
  blobstore/spdk/schema/schema.yaml). The fork lays out, for md_len = L metadata pages,
  T(L) = 1 + f(L) + max(f(L), f(C0), f(R)) + f(L) + L pages, with f(n) = ceil((5 + ceil(n / 8)) /
  4096) (the super block, the used-page mask, the used-cluster mask with its growth room, the
  used-blobid mask, the metadata pages; C0 = the store's clusters at creation, R = its growth
  reserve in clusters), and takes the largest L whose area fits in md_size
  (blobstore/spdk/lib/blob/blobstore.c, bs_md_area_pages() and bs_md_len_for_md_clusters()).
- md_size from the metadata ratio: L = ceil(ratio * R / 100) with R = max_growable_size / CS and
  max_growable_size = md_size + max_data_groups * D; md_size = roundup(T(L) * 4096, A), iterated
  from md_size = A until stable.
- The store reports as max_growable_size the room of its used-cluster mask,
  (mask pages * 4096 - 5) * 8 clusters (spdk_bs_get_max_growable_size()), at least the value
  given; the lab's own limit (max_data_groups) is the one it enforces, before any RPC.
- The stripe (stripe/design/DESIGN.md 2.1 and 11): a pool of N slices keeps a stripe unit U,
  dnv's FitStripe (model/capacity.go) of the default 1 MiB (the largest power of two at most
  1 MiB with U x N <= 4 MiB: 1 MiB up to 4 slices, 512 KiB at 5 to 8, 128 KiB at 32); N is 1 to
  32 (common.MaxSliceCntPerSp). A volume of N > 1 slices is a whole number of N x max(U, CS):
  each slice's lvol is then a whole number of units and of clusters, which the stripe and the
  view require (a 1 MiB cluster makes it N MiB). One slice has no stripe, and its volume is a
  whole number of MiB.

- Metadata inline (a pool option of the perf kit, md_inline): no metadata mirror; data group 0
  has data size D + md_size and is concat member 0, so the store's metadata region (md_size,
  unchanged) is its head; the members are [d0, d1, ...] at the same concat offsets as with a
  metadata mirror from d1 on, so the store's size, its growth and the bitmap mapping (member 0
  gets every region) are unchanged.

- The ratio (MD_RATIO, the lab's option --md-ratio) sizes the slice stores only. A DN's own store
  gets the DN agent's own ratio (doc/llm/dnagent.md DN29: enough metadata pages for its sides).

Lane defaults (data 256 MiB, 4 data groups at most, ratio 10): md_size 8 MiB, metadata side
9 MiB, data side 257 MiB, max_growable_size 1032 MiB, 104 metadata pages wanted, total_md_pages
2044, reported growth room 32728 clusters. md_size is at least the alignment (8 MiB), which holds
2044 pages, so at these sizes every ratio up to 100 gives the same store.

total_md_pages (md_len) of a slice store, 4 data groups at most, by data group size and ratio
(a dirty load reads each of them):

  data group                            ratio 100   ratio 25   ratio 10
  256 MiB (the lab suite)                   2,044      2,044      2,044
  1 GiB                                     6,140      2,044      2,044
  2 GiB (the kit's lane layout)            10,236      4,092      2,044
  128 GiB (the kit's aws-stage-a layout)  528,332    133,092     53,226
"""

import math

KiB = 1024
MiB = 1024 * KiB
GiB = 1024 * MiB

BLOCK_SIZE = 4096               # every leg, mirror, concat, store and volume
CLUSTER_SIZE = 1 * MiB          # a slice store's (a DN store's cluster is the extent size)
REGION_SIZE = 8 * MiB           # every mirror
MD_PAGE_SIZE = 4096             # blobstore metadata page
MD_RATIO = 10                   # metadata pages per 100 clusters of the largest store
UINT32_MAX = (1 << 32) - 1

# blobstore: sizeof(struct spdk_bs_md_mask), the header of each of the three masks
BS_MD_MASK_HEADER = 5

# dnv_mirror on-disk layout (mirror/module/dnv_mirror_format.h)
MIRROR_MAP_AREA_OFFSET = 8192           # leg offset of the saved-map area (after 2 superblocks)
MIRROR_MAP_BITS_PER_BLOCK = 32256       # (4096 - 64) * 8
MIRROR_MAP_COUNT = 5                    # maps 0..3 (slots) and 4 (unverified)
MIRROR_DATA_ALIGN = 1 * MiB             # data offset rounded up to 1 MiB
MIRROR_MAX_REGIONS = UINT32_MAX * MIRROR_MAP_BITS_PER_BLOCK

# dnv_stripe (stripe/design/DESIGN.md 2.1; common.MinStripeUnit, MaxStripeUnit,
# DefaultStripeUnit, MaxNvmeTcpCmdBytes and MaxSliceCntPerSp)
STRIPE_MIN_UNIT = 4 * KiB
STRIPE_MAX_UNIT = 1 * MiB
STRIPE_DEFAULT_UNIT = 1 * MiB
STRIPE_MAX_ROW = 4 * MiB                # unit x members
MAX_SLICES = 32                         # slices of a pool (members of a stripe)


def ceil_div(a, b):
    return -(-a // b)


def roundup(a, b):
    return ceil_div(a, b) * b


def lcm(a, b):
    return a * b // math.gcd(a, b)


def alignment(cluster_size=CLUSTER_SIZE, region_size=REGION_SIZE):
    """A: every concat member is a multiple of it."""
    return lcm(cluster_size, region_size)


# -- the mirror ---------------------------------------------------------------------------------

def mirror_map_area_blocks(region_count):
    """Blocks of the saved-map area: 5 * ceil(n / 32256) + 1."""
    return MIRROR_MAP_COUNT * ceil_div(region_count, MIRROR_MAP_BITS_PER_BLOCK) + 1


def mirror_data_offset(region_count):
    """The leg byte offset of a mirror's data, for region_count regions."""
    end = MIRROR_MAP_AREA_OFFSET + BLOCK_SIZE * mirror_map_area_blocks(region_count)
    return roundup(end, MIRROR_DATA_ALIGN)


def mirror_region_count(data_size, region_size=REGION_SIZE):
    """Regions of a mirror of data size data_size (a whole number of regions)."""
    if data_size <= 0 or data_size % region_size:
        raise ValueError('mirror data size %d is not a positive multiple of the region %d'
                         % (data_size, region_size))
    n = data_size // region_size
    if n > MIRROR_MAX_REGIONS:
        raise ValueError('mirror of %d regions is beyond the format' % n)
    return n


def side_size(data_size, region_size=REGION_SIZE):
    """A leg's side for a mirror of data size data_size: data offset + data size (bytes)."""
    return mirror_data_offset(mirror_region_count(data_size, region_size)) + data_size


def side_size_mib(data_size, region_size=REGION_SIZE):
    """side_size in MiB (always exact)."""
    s = side_size(data_size, region_size)
    if s % MiB:
        raise ValueError('side of %d bytes is not a whole number of MiB' % s)
    return s // MiB


def mirror_layout(leg_size, region_size=REGION_SIZE, want_data_size=0):
    """What dnv_mirror computes for legs of leg_size bytes (dnv_layout_compute()):
    (region_count, data_offset, data_size). want_data_size 0 takes the largest whole number of
    regions that fits; otherwise it must be a whole number of regions and fit. ValueError when
    it does not fit (the mirror's -ENOSPC) or is not a whole number of regions (-EINVAL)."""
    if region_size <= 0 or region_size % BLOCK_SIZE:
        raise ValueError('region size %r is not a multiple of %d' % (region_size, BLOCK_SIZE))

    def fits(n):
        off = mirror_data_offset(n)
        return off <= leg_size and n <= (leg_size - off) // region_size

    if want_data_size:
        n = mirror_region_count(want_data_size, region_size)
        if not fits(n):
            raise ValueError('%d bytes of data do not fit legs of %d bytes' % (want_data_size,
                                                                               leg_size))
    else:
        hi = min(leg_size // region_size, MIRROR_MAX_REGIONS)
        if hi == 0 or not fits(1):
            raise ValueError('no region fits legs of %d bytes' % leg_size)
        lo = 1
        while lo < hi:
            mid = lo + (hi - lo + 1) // 2
            if fits(mid):
                lo = mid
            else:
                hi = mid - 1
        n = lo
    return n, mirror_data_offset(n), n * region_size


# -- the store's metadata region ----------------------------------------------------------------

def md_mask_pages(bits, page=MD_PAGE_SIZE):
    """f(n): pages of a blobstore mask of n bits (5-byte header + the bits)."""
    return ceil_div(BS_MD_MASK_HEADER + ceil_div(bits, 8), page)


def md_area_pages(md_len, total_clusters, reserve_clusters, page=MD_PAGE_SIZE):
    """T(L): the metadata area in pages the fork lays out for md_len = L metadata pages."""
    len_mask = md_mask_pages(md_len, page)
    room = max(len_mask, md_mask_pages(total_clusters, page), md_mask_pages(reserve_clusters, page))
    return 1 + len_mask + room + len_mask + md_len


def md_len_for(md_size, total_clusters, reserve_clusters, cluster_size=CLUSTER_SIZE,
               page=MD_PAGE_SIZE):
    """The md_len (total_md_pages) a store created with md_size gets: the largest L whose area
    fits in md_size, if that area also ends in md_size's last cluster. ValueError when the store
    would refuse md_size (-EINVAL)."""
    if md_size <= 0 or md_size % cluster_size:
        raise ValueError('md_size %d is not a positive multiple of the cluster %d'
                         % (md_size, cluster_size))
    md_clusters = md_size // cluster_size
    ppc = cluster_size // page
    limit = min(md_clusters * ppc, UINT32_MAX)
    lo, hi = 0, limit
    while lo < hi:
        mid = lo + (hi - lo + 1) // 2
        if md_area_pages(mid, total_clusters, reserve_clusters, page) <= limit:
            lo = mid
        else:
            hi = mid - 1
    if lo == 0:
        raise ValueError('md_size %d holds no metadata page' % md_size)
    area = md_area_pages(lo, total_clusters, reserve_clusters, page)
    if ceil_div(area, ppc) != md_clusters:
        raise ValueError('md_size %d: the metadata area ends before its last cluster' % md_size)
    return lo


def md_start_for(md_size, total_clusters, reserve_clusters, cluster_size=CLUSTER_SIZE,
                 page=MD_PAGE_SIZE):
    """The first metadata page (md_start) of a store created with md_size."""
    L = md_len_for(md_size, total_clusters, reserve_clusters, cluster_size, page)
    return md_area_pages(L, total_clusters, reserve_clusters, page) - L


def reported_max_growable_size(md_size, total_clusters, reserve_clusters,
                               cluster_size=CLUSTER_SIZE, page=MD_PAGE_SIZE):
    """What bdev_lvol_get_lvstores reports as max_growable_size for a store created with
    md_size: the room of the used-cluster mask reserved at creation."""
    L = md_len_for(md_size, total_clusters, reserve_clusters, cluster_size, page)
    room = max(md_mask_pages(L, page), md_mask_pages(total_clusters, page),
               md_mask_pages(reserve_clusters, page))
    clusters = min((room * page - BS_MD_MASK_HEADER) * 8, UINT32_MAX)
    return clusters * cluster_size


def md_size_for(data_size, max_data_groups, ratio=MD_RATIO, initial_data_groups=1,
                cluster_size=CLUSTER_SIZE, region_size=REGION_SIZE, page=MD_PAGE_SIZE):
    """md_size of a slice whose data groups are data_size each, from initial_data_groups at
    creation up to max_data_groups: the metadata ratio applied to the largest store, the masks
    added, rounded up to the alignment. Returns md_size in bytes."""
    a = alignment(cluster_size, region_size)
    if data_size <= 0 or data_size % a:
        raise ValueError('data size %d is not a positive multiple of %d' % (data_size, a))
    if not 1 <= initial_data_groups <= max_data_groups:
        raise ValueError('initial data groups %d outside 1..%d' % (initial_data_groups,
                                                                 max_data_groups))
    if ratio <= 0:
        raise ValueError('metadata ratio must be positive')
    md_size = a
    for _ in range(64):
        reserve = ceil_div(md_size + max_data_groups * data_size, cluster_size)
        at_creation = (md_size + initial_data_groups * data_size) // cluster_size
        want = ceil_div(ratio * reserve, 100)
        need = roundup(md_area_pages(want, at_creation, reserve, page) * page, a)
        if need <= md_size:
            return md_size
        md_size = need
    raise ValueError('md_size did not settle')     # not reached: it grows by less each round


class SliceSizes:
    """Every size of one slice, from the pool's parameters.

    data_size: D, each data group's (mirror's) data size; max_data_groups: the most data groups
    the slice may grow to; ratio: metadata pages per 100 clusters of the largest store;
    initial_data_groups: data groups at creation.

    Attributes: cluster_size, region_size, block_size, alignment, data_size, max_data_groups,
    ratio, initial_data_groups; md_size (= the metadata mirror's data size = concat member 0);
    md_regions, data_regions (per mirror); md_side_size, data_side_size (bytes) and
    md_side_mib, data_side_mib; md_data_offset, data_data_offset (the mirrors' data offsets);
    max_growable_size (given to bdev_lvol_create_lvstore); reserve_clusters;
    md_len (the store's total_md_pages), md_start; md_pages_wanted (the ratio's L);
    reported_max_growable_size (what bdev_lvol_get_lvstores reports).
    md_inline: no metadata mirror (module docstring); d0_size (data group 0's data size: D, or
    D + md_size inline), d0_side_size, d0_side_mib.
    """

    def __init__(self, data_size, max_data_groups, ratio=MD_RATIO, initial_data_groups=1,
                 cluster_size=CLUSTER_SIZE, region_size=REGION_SIZE, page=MD_PAGE_SIZE,
                 md_inline=False):
        self.block_size = BLOCK_SIZE
        self.cluster_size = cluster_size
        self.region_size = region_size
        self.page = page
        self.alignment = alignment(cluster_size, region_size)
        self.data_size = data_size
        self.max_data_groups = max_data_groups
        self.ratio = ratio
        self.initial_data_groups = initial_data_groups
        self.md_size = md_size_for(data_size, max_data_groups, ratio, initial_data_groups,
                                   cluster_size, region_size, page)
        self.max_growable_size = self.md_size + max_data_groups * data_size
        self.reserve_clusters = ceil_div(self.max_growable_size, cluster_size)
        self.creation_clusters = self.store_size(initial_data_groups) // cluster_size
        self.md_pages_wanted = ceil_div(ratio * self.reserve_clusters, 100)
        self.md_len = md_len_for(self.md_size, self.creation_clusters, self.reserve_clusters,
                                 cluster_size, page)
        self.md_start = md_start_for(self.md_size, self.creation_clusters,
                                     self.reserve_clusters, cluster_size, page)
        if self.md_len < self.md_pages_wanted:
            raise ValueError('md_size %d gives %d metadata pages, below the %d wanted'
                             % (self.md_size, self.md_len, self.md_pages_wanted))
        self.reported_max_growable_size = reported_max_growable_size(
            self.md_size, self.creation_clusters, self.reserve_clusters, cluster_size, page)
        self.md_regions = mirror_region_count(self.md_size, region_size)
        self.data_regions = mirror_region_count(data_size, region_size)
        self.md_data_offset = mirror_data_offset(self.md_regions)
        self.data_data_offset = mirror_data_offset(self.data_regions)
        self.md_side_size = side_size(self.md_size, region_size)
        self.data_side_size = side_size(data_size, region_size)
        self.md_side_mib = side_size_mib(self.md_size, region_size)
        self.data_side_mib = side_size_mib(data_size, region_size)
        self.md_inline = bool(md_inline)
        self.d0_size = data_size + (self.md_size if self.md_inline else 0)
        self.d0_side_size = side_size(self.d0_size, region_size)
        self.d0_side_mib = side_size_mib(self.d0_size, region_size)

    # -- derived values ---------------------------------------------------------------------

    def store_size(self, data_groups):
        """The concat's (the store bdev's) size with data_groups data mirrors."""
        return self.md_size + data_groups * self.data_size

    def total_data_clusters(self, data_groups):
        """bdev_lvol_get_lvstores total_data_clusters once the store spans data_groups."""
        return data_groups * self.data_size // self.cluster_size

    def md_clusters(self):
        """Clusters of the metadata region (the store's used clusters always list them)."""
        return self.md_size // self.cluster_size

    def may_grow(self, data_groups):
        """True if a slice with data_groups data mirrors may get one more (the lab's limit,
        checked before any RPC)."""
        return data_groups + 1 <= self.max_data_groups

    def side_sizes(self, data_groups=None):
        """Bytes a slice takes on each DN that holds one leg of every group of it."""
        n = self.initial_data_groups if data_groups is None else data_groups
        if self.md_inline:
            return self.d0_side_size + (n - 1) * self.data_side_size
        return self.md_side_size + n * self.data_side_size

    def member_offsets(self, data_groups):
        """[(offset, size)] of the concat's members: [md, d0, d1, ...] ([d0, d1, ...] with the
        metadata inline, d0 holding it)."""
        if self.md_inline:
            out = [(0, self.d0_size)]
            for i in range(1, data_groups):
                out.append((self.md_size + i * self.data_size, self.data_size))
            return out
        out = [(0, self.md_size)]
        for i in range(data_groups):
            out.append((self.md_size + i * self.data_size, self.data_size))
        return out

    def as_dict(self):
        keys = ('block_size', 'cluster_size', 'region_size', 'alignment', 'data_size',
                'max_data_groups', 'ratio', 'initial_data_groups', 'md_size',
                'max_growable_size', 'reserve_clusters', 'creation_clusters', 'md_pages_wanted',
                'md_len', 'md_start', 'reported_max_growable_size', 'md_regions',
                'data_regions', 'md_data_offset', 'data_data_offset', 'md_side_size',
                'data_side_size', 'md_side_mib', 'data_side_mib')
        if self.md_inline:
            keys += ('md_inline', 'd0_size', 'd0_side_size', 'd0_side_mib')
        return {k: getattr(self, k) for k in keys}

    def __repr__(self):
        if self.md_inline:
            return ('SliceSizes(D %d MiB, groups <= %d, ratio %d: md_size %d MiB inline in d0, '
                    'sides %d (d0) + %d MiB, max_growable_size %d, md_len %d)'
                    % (self.data_size // MiB, self.max_data_groups, self.ratio,
                       self.md_size // MiB, self.d0_side_mib, self.data_side_mib,
                       self.max_growable_size, self.md_len))
        return ('SliceSizes(D %d MiB, groups <= %d, ratio %d: md_size %d MiB, sides %d + %d MiB, '
                'max_growable_size %d, md_len %d)'
                % (self.data_size // MiB, self.max_data_groups, self.ratio, self.md_size // MiB,
                   self.md_side_mib, self.data_side_mib, self.max_growable_size, self.md_len))


# -- members and volumes ------------------------------------------------------------------------

def check_member(size, align=None):
    """ValueError unless size is a positive multiple of the alignment (dnv_concat_create
    refuses other members)."""
    align = align or alignment()
    if size <= 0 or size % align:
        raise ValueError('concat member of %d bytes is not a positive multiple of %d'
                         % (size, align))
    return size


def volume_size_mib(size):
    """A volume's size_in_mib for bdev_lvol_create (a volume is a whole number of MiB)."""
    if size <= 0 or size % MiB:
        raise ValueError('volume size %d is not a positive whole number of MiB' % size)
    return size // MiB


def volume_blocks(size):
    """A volume's gate size in 4096-byte blocks."""
    volume_size_mib(size)
    return size // BLOCK_SIZE


# -- the stripe ---------------------------------------------------------------------------------

def fit_stripe(slices, unit=STRIPE_DEFAULT_UNIT):
    """dnv's FitStripe (model/capacity.go): unit if unit x slices fits in 4 MiB, else the
    largest power of two at or below 4 MiB / slices (at least 4 KiB). The unit a pool of `slices`
    slices keeps (1 MiB up to 4 slices); ValueError outside 1 to 32 slices."""
    if isinstance(slices, bool) or not isinstance(slices, int) or \
            not 1 <= slices <= MAX_SLICES:
        raise ValueError('a pool has 1 to %d slices, not %r' % (MAX_SLICES, slices))
    fit = STRIPE_MAX_ROW // slices
    if unit <= fit:
        return unit
    if fit < STRIPE_MIN_UNIT:
        return STRIPE_MIN_UNIT
    return 1 << (fit.bit_length() - 1)


def volume_quantum(slices, unit=STRIPE_DEFAULT_UNIT, cluster_size=CLUSTER_SIZE):
    """What a volume's size must be a whole number of: N x max(U, CS) over N > 1 slices
    (stripe/design/DESIGN.md 11: every slice's lvol a whole number of units and of clusters);
    1 MiB at one slice."""
    if slices <= 1:
        return MiB
    return slices * max(unit, cluster_size)


def check_volume_size(size, slices, unit=STRIPE_DEFAULT_UNIT, cluster_size=CLUSTER_SIZE):
    """ValueError unless a volume of size bytes fits a pool of `slices` slices with stripe unit
    `unit`: a positive whole number of MiB, and of volume_quantum() over several slices."""
    volume_size_mib(size)
    q = volume_quantum(slices, unit, cluster_size)
    if size % q:
        raise ValueError('volume size %d over %d slices is not a whole number of %d bytes '
                         '(N x max(unit %d, cluster %d))' % (size, slices, q, unit,
                                                             cluster_size))
    return size


def store_cluster_of(concat_offset, cluster_size=CLUSTER_SIZE):
    """The store cluster that holds a concat byte offset."""
    return concat_offset // cluster_size


def leg_offset_of_cluster(cluster, member_offset, member_size, data_offset,
                          cluster_size=CLUSTER_SIZE):
    """The leg byte offset of store cluster `cluster` in the mirror that is the concat member
    at member_offset (data_offset: that mirror's data offset). ValueError if the cluster is not
    in the member."""
    b = cluster * cluster_size
    if not member_offset <= b < member_offset + member_size:
        raise ValueError('cluster %d is not in the member at %d (+%d)' % (cluster, member_offset,
                                                                       member_size))
    return data_offset + b - member_offset
