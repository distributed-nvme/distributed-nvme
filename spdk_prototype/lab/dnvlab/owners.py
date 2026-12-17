# SPDX-License-Identifier: MIT
# Copyright (c) 2026 dnv authors
"""Cluster owners on a store's metadata image (the consistency campaign, campaign.py, runs it
after every injected error): no cluster mapped by two blobs (or twice by one), and the
used-cluster mask equal to the union of every blob's map plus the metadata clusters. A test
tool, a small function over the fork's bsinspect.py parsers
(blobstore/spdk/test/lvol/dnv/bsinspect.py, test/lvol/dnv/ in a stage), not a fork change.

The image is the metadata mirror's data (inspect.md_image: the store's first md_size bytes, all
its metadata). The masks on disk are those of the last clean unload, so the check wants a clean
image (super block clean=1): read it after a planned handover's release (the old primary
unloaded the store clean, the new one has not loaded it yet) or after a clean unload at a case's
end. On an image that is not clean it reports that and checks only the maps.

How the maps are read (the blobstore's on-disk format, lib/blob/blobstore.h): the used-blob-id
mask names each blob's root page (blob id 0x1_0000_0000 | page); its chain's descriptors hold
an extent table (the indexes of its extent pages) or, in the older format, extent runs; each
extent page holds {start_cluster_idx, cluster_idx[]}, a cluster number per blob cluster (0:
not allocated). The metadata clusters are the first ceil((md_start + md_len) * md_page_size /
cluster_size) (bs_load_write_used_md).

owner_problems() is pure and tested in lab/tests/unit/test_snapshots.py, read_maps() over
bsinspect's own synthetic image there too.
"""

import importlib.util
import math
import os
import struct

_BS = {}


def load_bsinspect(path=None):
    """bsinspect.py as a module (from the stage or the tree by default)."""
    if path is None:
        from . import inspect as lin    # the lab's inspect (dnvlab.inspect), not Python's
        path = lin.bsinspect_path()
        if path is None:
            raise RuntimeError('bsinspect.py is neither in the stage nor in the tree')
    mod = _BS.get(path)
    if mod is None:
        spec = importlib.util.spec_from_file_location('dnvlab_bsinspect', path)
        mod = importlib.util.module_from_spec(spec)
        spec.loader.exec_module(mod)
        _BS[path] = mod
    return mod


def _extent_page_clusters(bs, payload):
    """(start index, [cluster numbers]) of an extent page descriptor's payload."""
    start = struct.unpack_from('<I', payload, 0)[0]
    n = (len(payload) - 4) // 4
    return start, list(struct.unpack_from('<%dI' % n, payload, 4)) if n else []


def _rle_clusters(payload):
    """[(index, cluster)] of an extent-run descriptor's payload ({cluster_idx, length} pairs,
    cluster_idx 0: a run not allocated)."""
    out, idx = [], 0
    for k in range(len(payload) // 8):
        first, length = struct.unpack_from('<II', payload, 8 * k)
        for j in range(length):
            if first:
                out.append((idx + j, first + j))
        idx += length
    return out


def read_maps(img_path, bs=None):
    """The image's super block facts and every blob's map: {'clean', 'cluster_size',
    'md_clusters', 'mask' (set of used clusters, None if not read), 'blobs' {blob id: {'name',
    'map': [(index, cluster)]}}, 'errors' [text]}."""
    bs = bs or load_bsinspect()
    img = bs.Image(img_path)
    out = {'blobs': {}, 'errors': [], 'mask': None}
    try:
        sb = bs.load_super(img)
        out['clean'] = int(sb.clean)
        out['cluster_size'] = int(sb.cluster_size)
        out['md_clusters'] = int(math.ceil((sb.md_start + sb.md_len) * sb.mps
                                           / float(sb.cluster_size)))
        cm = bs.read_mask(img, sb, sb.used_cluster_mask_start, sb.used_cluster_mask_len,
                          bs.MASK_USED_CLUSTERS)
        out['mask'] = set(cm[3]) if cm else set()
        bm = bs.read_mask(img, sb, sb.used_blobid_mask_start, sb.used_blobid_mask_len,
                          bs.MASK_USED_BLOBIDS)
        for idx in (bm[3] if bm else []):
            bid = bs.BLOBID_HIGH_BIT | idx
            try:
                pages = bs.load_chain(img, sb, idx, False)
            except bs.BsError as e:
                out['errors'].append('blob 0x%x: %s' % (bid, e))
                continue
            m, eps = [], []
            for p in pages:
                descs, _u, _r = bs.walk_descriptors(p.raw)
                for d in descs:
                    if d.type == bs.DESC_EXTENT_TABLE:
                        _n, ents = bs.parse_extent_table(d.payload)
                        eps.extend(pi for pi, _np in ents if pi)
                    elif d.type == bs.DESC_EXTENT_RLE:
                        m.extend(_rle_clusters(d.payload))
                    elif d.type == bs.DESC_EXTENT_PAGE:
                        start, cl = _extent_page_clusters(bs, d.payload)
                        m.extend((start + i, c) for i, c in enumerate(cl) if c)
            for e in eps:
                try:
                    ep = bs.read_md_page(img, sb, e)
                    bs.check_page_crc(ep, False)
                    descs, _u, _r = bs.walk_descriptors(ep.raw)
                except bs.BsError as ex:
                    out['errors'].append('blob 0x%x: extent page %d: %s' % (bid, e, ex))
                    continue
                for d in descs:
                    if d.type == bs.DESC_EXTENT_PAGE:
                        start, cl = _extent_page_clusters(bs, d.payload)
                        m.extend((start + i, c) for i, c in enumerate(cl) if c)
            out['blobs'][bid] = {'name': bs.page_name(pages[0].raw), 'map': sorted(m)}
    finally:
        img.close()
    return out


def owner_problems(blobs, mask, md_clusters):
    """[] if no cluster is mapped by two blobs or twice by one, and (mask not None) the used
    clusters are exactly the mapped ones plus the md_clusters metadata clusters. blobs: {blob
    id: [(index, cluster)]}."""
    owners = {}
    for bid in sorted(blobs):
        for idx, c in blobs[bid]:
            owners.setdefault(c, []).append((bid, idx))
    out = []
    for c in sorted(owners):
        if len(owners[c]) > 1:
            out.append('cluster %d mapped %d times: %s' % (c, len(owners[c]), ', '.join(
                'blob 0x%x index %d' % x for x in owners[c])))
        if c < md_clusters:
            out.append('cluster %d is a metadata cluster, mapped by %s' % (c, ', '.join(
                'blob 0x%x' % x[0] for x in owners[c])))
    if mask is not None:
        want = set(owners) | set(range(md_clusters))
        leak = sorted(set(mask) - want)
        lost = sorted(want - set(mask))
        if leak:
            out.append('%d clusters used but mapped by no blob: %s' % (len(leak), leak[:16]))
        if lost:
            out.append('%d clusters mapped but not marked used: %s' % (len(lost), lost[:16]))
    return out


def check_image(img_path, bs=None):
    """read_maps() and owner_problems() of an image: {'clean', 'blobs', 'mapped', 'used',
    'md_clusters', 'names', 'problems'}."""
    m = read_maps(img_path, bs)
    clean = m.get('clean')
    probs = list(m['errors'])
    if clean != 1:
        probs.append('the image is not clean (clean=%s): its masks are stale, only the maps '
                     'were checked' % clean)
    probs += owner_problems({b: x['map'] for b, x in m['blobs'].items()},
                            m['mask'] if clean == 1 else None, m.get('md_clusters', 0))
    return {'clean': clean, 'blobs': len(m['blobs']),
            'mapped': sum(len(x['map']) for x in m['blobs'].values()),
            'used': None if m['mask'] is None else len(m['mask']),
            'md_clusters': m.get('md_clusters'),
            'names': sorted(x['name'] or '' for x in m['blobs'].values()), 'problems': probs}


def check_pool(w, pool, path, slc=0):
    """The metadata image of the pool's slice of index slc (slice 0 by default; its resync
    source leg, read on its DN) written to path, then check_image() (lane only; the store must
    be unloaded clean)."""
    from . import inspect as lin
    leg, _sbs = lin.md_source_leg(w, pool, slc)
    n = lin.md_image(w, pool, leg, path)
    res = check_image(path)
    res['bytes'] = n
    return res


def check_slices(w, pool, path):
    """check_pool() of every slice of the pool: at one slice its result itself (the image at
    path); over several the results merged, each slice's image at path with "-<index>"
    before its extension, its problems prefixed with the slice ("slices" holds each one's)."""
    p = w.record.pool(pool)
    if len(p.slices) == 1:
        return check_pool(w, pool, path)
    root, ext = os.path.splitext(path)
    each = [check_pool(w, pool, '%s-%d%s' % (root, i, ext), i) for i in range(len(p.slices))]
    out = {'problems': ['slice %d: %s' % (i, x) for i, r_ in enumerate(each)
                        for x in r_['problems']],
           'slices': each}
    for k in ('clean', 'blobs', 'mapped', 'used', 'names'):
        out[k] = [r_.get(k) for r_ in each]
    return out
