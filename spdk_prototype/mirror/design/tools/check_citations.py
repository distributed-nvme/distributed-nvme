#!/usr/bin/env python3
"""Check every SPDK citation in this folder against the SPDK source tree.

Two checks:
1. Every row of CITATIONS.md names a file and a line (or a short range) in
   the SPDK tree, and its quote is an exact substring of one of those lines.
2. Every inline reference `spdk-26.09/<path>:<line>[-<line>]` in the other
   Markdown files of this folder has a row in CITATIONS.md, so each one is
   backed by a checked quote.

Usage:
    python3 tools/check_citations.py [--spdk PATH]

PATH defaults to spdk-26.09 at the top of the spdk_prototype folder (two
levels above this folder), the SPDK tree scripts/bootstrap.sh makes. Exit
status 0 means every citation checked out.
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
    ap.add_argument("--spdk", default=os.path.join(
        os.path.dirname(os.path.dirname(FOLDER)), "spdk-26.09"))
    args = ap.parse_args()
    spdk = args.spdk
    cit = os.path.join(FOLDER, "CITATIONS.md")
    rows = load_rows(cit)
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
    for root, _dirs, files in os.walk(FOLDER):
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
                                  % (os.path.relpath(p, FOLDER), n, m.group(0)))
                            bad += 1
    print("%d citation rows, %d inline references, %d problems"
          % (len(rows), refs, bad))
    sys.exit(1 if bad else 0)


if __name__ == "__main__":
    main()
