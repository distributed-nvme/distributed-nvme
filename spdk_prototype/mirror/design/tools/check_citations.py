#!/usr/bin/env python3
"""Check every SPDK citation in a folder against the SPDK source tree.

The folder is this tool's own (mirror/design) unless --folder names another,
such as a module's design folder; it must hold a CITATIONS.md. Two checks:
1. Every row of the folder's CITATIONS.md names a file and a line (or a short
   range) in the SPDK tree, and its quote is an exact substring of one of
   those lines.
2. Every inline reference `spdk-26.09/<path>:<line>[-<line>]` in the other
   Markdown files of the folder (and its subfolders) has a row in its
   CITATIONS.md, so each one is backed by a checked quote.

Usage:
    python3 tools/check_citations.py [--spdk PATH] [--folder DIR]

PATH defaults to spdk-26.09 at the top of the spdk_prototype folder (two
levels above the folder checked), the SPDK tree scripts/bootstrap.sh makes.
Exit status 0 means every citation checked out. `make check-citations` runs
it once per folder: this one, and every other <folder>/design/ of the
spdk_prototype folder that holds a CITATIONS.md (with --folder; without it
the tool checks this folder).
"""

import argparse
import os
import re
import sys

HERE = os.path.dirname(os.path.abspath(__file__))
FOLDER = os.path.dirname(HERE)
REF = re.compile(r"`spdk-26\.09/([^`:\s]+):(\d+)(?:-(\d+))?`")
ROW = re.compile(r'^\|\s*`spdk-26\.09/([^`:\s]+):(\d+)(?:-(\d+))?`\s*\|\s*"(.*)"\s*\|')


def load_rows(path):
    rows = {}
    with open(path, encoding="utf-8") as f:
        for n, line in enumerate(f, 1):
            m = ROW.match(line)
            if m:
                key = (m.group(1), int(m.group(2)),
                       int(m.group(3)) if m.group(3) else None)
                rows[key] = (m.group(4), n)
    return rows


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("--folder", default=FOLDER,
                    help="the folder to check (default: mirror/design)")
    ap.add_argument("--spdk", help="the SPDK tree (default: spdk-26.09 two "
                    "levels above the folder)")
    args = ap.parse_args()
    folder = os.path.abspath(args.folder)
    spdk = args.spdk or os.path.join(
        os.path.dirname(os.path.dirname(folder)), "spdk-26.09")
    cit = os.path.join(folder, "CITATIONS.md")
    if not os.path.isfile(cit):
        print("%s: no CITATIONS.md (a folder whose Markdown cites SPDK keeps "
              "one, with a row per reference)" % os.path.relpath(folder))
        sys.exit(1)
    rows = load_rows(cit)
    if rows and not os.path.isdir(spdk):
        print("no SPDK tree at %s (give its path with --spdk)" % spdk)
        sys.exit(1)
    bad = 0
    cache = {}
    for (path, l1, l2), (quote, n) in sorted(rows.items()):
        full = os.path.join(spdk, path)
        if full not in cache:
            try:
                with open(full, encoding="utf-8", errors="replace") as f:
                    cache[full] = f.read().split("\n")
            except OSError:
                cache[full] = None
        lines = cache[full]
        if lines is None:
            print("CITATIONS.md:%d: no such file %s" % (n, path))
            bad += 1
            continue
        last = l2 or l1
        if l1 < 1 or last > len(lines) or last < l1:
            print("CITATIONS.md:%d: line range %d-%d outside %s (%d lines)"
                  % (n, l1, last, path, len(lines)))
            bad += 1
            continue
        if not any(quote in lines[i - 1] for i in range(l1, last + 1)):
            print("CITATIONS.md:%d: quote not found at %s:%s: \"%s\""
                  % (n, path, "%d-%d" % (l1, last) if l2 else l1, quote))
            bad += 1
    refs = 0
    for root, _dirs, files in os.walk(folder):
        for name in files:
            if not name.endswith(".md") or name == "CITATIONS.md":
                continue
            p = os.path.join(root, name)
            with open(p, encoding="utf-8") as f:
                for n, line in enumerate(f, 1):
                    for m in REF.finditer(line):
                        refs += 1
                        key = (m.group(1), int(m.group(2)),
                               int(m.group(3)) if m.group(3) else None)
                        if key not in rows:
                            print("%s:%d: %s has no row in CITATIONS.md"
                                  % (os.path.relpath(p, folder), n, m.group(0)))
                            bad += 1
    print("%d citation rows, %d inline references, %d problems"
          % (len(rows), refs, bad))
    sys.exit(1 if bad else 0)


if __name__ == "__main__":
    main()
