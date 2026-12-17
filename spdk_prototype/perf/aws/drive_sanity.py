#!/usr/bin/env python3
# SPDX-License-Identifier: MIT
# Copyright (c) 2026 dnv authors
"""The drive-sanity check of an AWS run: did the raw drive reach at least half of its documented
4 KiB random-read and random-write IOPS? Runs on the build host, on a run's collected results.

    python3 perf/aws/drive_sanity.py <perf.json | a results folder holding exactly one perf.json>
    python3 perf/aws/drive_sanity.py --read 400000 --write 220000 <...>

The documented figures (per drive) come from the run's layout as perf.json records it,
meta.layout.devices.documented_iops {"rand_read_4k", "rand_write_4k"}; --read and --write
override them. The rows taken are the raw case's bare rows (stack and case "raw", variant empty:
the drive without the block-size adapter) of rand-read-4k and floor-rand-read-4k, and of
rand-write-4k and floor-rand-write-4k, from any host (fio over NVMe/TCP, spdk_nvme_perf over
NVMe/TCP or on the drive itself); the best IOPS of each family is held against half of its
figure. The adapter's rows (variant "blk4k", of any case of the raw stack) are printed for
information only: they show what the adapter costs, not what the drive can do. Rows without a
number (n/a) are skipped.

It prints each figure, the best row with its host and queue depth, the bar, and then
"drive sanity: PASS" or "drive sanity: FAIL". Exit status 0 pass, 1 fail, 2 unusable input (no
such file, not a perf.json, no figures, no raw row of a family). It reads one file and writes
nothing.
"""

import argparse
import json
import os
import sys

READ = ('rand-read-4k', 'floor-rand-read-4k')
WRITE = ('rand-write-4k', 'floor-rand-write-4k')
SHARE = 0.5                    # the bar: half of the documented figure
ADAPTER = 'blk4k'              # the variant of the raw case's rows through the adapter
BARE = 'raw'                   # the case (config) of the bare drive's rows: another case of the
                               # raw stack (rows through the adapter may be a case of their own)
                               # never counts as the bare drive
FIGURES = 'meta.layout.devices.documented_iops'


class Unusable(ValueError):
    """Input the check cannot judge (exit status 2)."""


def find(path):
    """The perf.json named by path: the file itself, or the one perf.json below a folder."""
    if os.path.isfile(path):
        return path
    if not os.path.isdir(path):
        raise Unusable('%s: no such file or folder' % path)
    found = sorted(os.path.join(d, 'perf.json') for d, _, files in os.walk(path)
                   if 'perf.json' in files)
    if len(found) != 1:
        raise Unusable('%s holds %d perf.json files, not one%s' % (
            path, len(found), ': ' + ', '.join(found) if found else ''))
    return found[0]


def load(path):
    try:
        with open(path) as f:
            doc = json.load(f)
    except (OSError, ValueError) as e:
        raise Unusable('%s: %s' % (path, e))
    if not isinstance(doc, dict) or not isinstance(doc.get('rows'), list):
        raise Unusable('%s: not a perf.json of the kit (no "rows")' % path)
    return doc


def figures(doc, read=None, write=None):
    """(read, write): the documented IOPS per drive, from the layout perf.json records unless
    given."""
    meta = doc.get('meta') if isinstance(doc.get('meta'), dict) else {}
    lay = meta.get('layout') if isinstance(meta.get('layout'), dict) else {}
    dev = lay.get('devices') if isinstance(lay.get('devices'), dict) else {}
    doc_iops = dev.get('documented_iops') if isinstance(dev.get('documented_iops'), dict) else {}
    out = []
    for given, key in ((read, 'rand_read_4k'), (write, 'rand_write_4k')):
        v = given if given is not None else doc_iops.get(key)
        if isinstance(v, bool) or not isinstance(v, (int, float)) or v <= 0:
            raise Unusable('no documented %s figure: %s.%s is %r (or give --%s)'
                           % (key, FIGURES, key, v, 'read' if key == 'rand_read_4k' else 'write'))
        out.append(v)
    return tuple(out)


def iops(row):
    v = row.get('IOPS')
    return v if isinstance(v, (int, float)) and not isinstance(v, bool) else None


def best(rows, metrics, variant='', config=None):
    """The raw stack's row of the highest IOPS among metrics with that variant (and of that
    case, config, when given), or None."""
    c = [r for r in rows if isinstance(r, dict) and r.get('stack') == 'raw'
         and r.get('metric') in metrics and (r.get('variant') or '') == variant
         and (config is None or r.get('config') == config) and iops(r) is not None]
    return max(c, key=iops) if c else None


def where(row):
    return '%s, host %s, QD %s' % (row.get('metric'), row.get('host'), row.get('QD'))


def verdict(doc, read=None, write=None):
    """(passed, lines); Unusable when the figures or a family's rows are missing."""
    rd, wr = figures(doc, read, write)
    rows = doc['rows']
    lines = []
    if doc.get('banner'):
        lines.append(doc['banner'])
    lines.append('documented 4 KiB IOPS per drive: random read %d, random write %d (%s)'
                 % (rd, wr, 'given' if read is not None or write is not None else FIGURES))
    ok = True
    for name, metrics, fig in (('random read', READ, rd), ('random write', WRITE, wr)):
        r = best(rows, metrics, config=BARE)
        if r is None:
            raise Unusable('no raw %s row with a number (%s, case %s, variant empty): did the '
                           'raw case run?' % (name, ' or '.join(metrics), BARE))
        bar = SHARE * fig
        good = iops(r) >= bar
        ok = ok and good
        lines.append('%s: best %.0f IOPS (%s) against the bar %.0f (half of %d): %s'
                     % (name, iops(r), where(r), bar, fig, 'pass' if good else 'FAIL'))
    for name, metrics in (('random read', READ), ('random write', WRITE)):
        r = best(rows, metrics, ADAPTER)
        if r is not None:
            lines.append('through the adapter (information only): %s best %.0f IOPS (%s)'
                         % (name, iops(r), where(r)))
    lines.append('drive sanity: %s' % ('PASS' if ok else 'FAIL'))
    return ok, lines


def main(argv=None):
    ap = argparse.ArgumentParser(description=__doc__.split('\n\n')[0],
                                 formatter_class=argparse.RawDescriptionHelpFormatter,
                                 epilog=__doc__.split('\n\n', 1)[1])
    ap.add_argument('path', help='a perf.json, or a results folder holding exactly one')
    ap.add_argument('--read', type=float, help='the documented random-read IOPS per drive')
    ap.add_argument('--write', type=float, help='the documented random-write IOPS per drive')
    a = ap.parse_args(argv)
    try:
        path = find(a.path)
        ok, lines = verdict(load(path), a.read, a.write)
    except Unusable as e:
        sys.stderr.write('drive_sanity: %s\n' % e)
        print('drive sanity: unusable input')
        return 2
    print('perf.json: %s' % path)
    for ln in lines:
        print(ln)
    return 0 if ok else 1


if __name__ == '__main__':
    sys.exit(main())
