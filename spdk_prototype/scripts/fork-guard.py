#!/usr/bin/env python3
# SPDX-License-Identifier: MIT
# Copyright (c) 2026 dnv authors
"""Guard against stock SPDK files in fork builds (plan 5.6).

Rule: no fork object, and no program that compiles fork sources into itself,
may depend on a stock SPDK file whose path also exists in the fork
(blobstore/spdk). Such a build links cleanly and corrupts data: the fork's
private lib/blob/blobstore.h differs from the stock one, and nothing but this
check notices when the stock one is used.

The input is the dependency files (.d) the compiler wrote. Dependencies on
files of the compile directory are written there as relative paths; they are
resolved against the compile directory, otherwise the guard would see
nothing. An installed SPDK header (SPDK_DIR/build/include/<x>) counts as the
stock include/<x>.

Usage:
    fork-guard.py --spdk SPDK_DIR --fork FORK_DIR [--label TEXT]
                  [-C COMPILE_DIR] DEPFILE... [-C COMPILE_DIR DEPFILE...]

-C sets the compile directory for the .d files after it; without -C (or
after "-C -") a .d file's own directory is used (SPDK's Makefiles compile in
the directory of their output). Every dependency a freshly written .d file
names exists; one that does not means a wrong or missing -C, and the guard
would be blind: that is bad input too. Exit status: 0 clean, 1 a stock file
was used, 2 bad input (a missing or empty .d file, no .d file at all, a
dependency that does not exist).
"""

import os
import re
import sys

TARGET = re.compile(r"^(.*?[^\\]):(?:\s|$)")


def usage(msg):
    sys.stderr.write("fork-guard: %s\n" % msg)
    sys.stderr.write(__doc__.split("Usage:")[1].split("-C sets")[0])
    sys.exit(2)


def parse_args(argv):
    spdk = fork = None
    label = None
    groups = []  # (compile dir or None, depfile)
    cdir = None
    i = 0
    while i < len(argv):
        a = argv[i]
        if a in ("--spdk", "--fork", "--label", "-C"):
            if i + 1 >= len(argv):
                usage("%s needs a value" % a)
            v = argv[i + 1]
            if a == "--spdk":
                spdk = v
            elif a == "--fork":
                fork = v
            elif a == "--label":
                label = v
            else:
                cdir = None if v == "-" else v
            i += 2
            continue
        if a in ("-h", "--help"):
            sys.stdout.write(__doc__)
            sys.exit(0)
        if a.startswith("-"):
            usage("unknown option %s" % a)
        groups.append((cdir, a))
        i += 1
    if not spdk or not fork:
        usage("--spdk and --fork are required")
    if not groups:
        usage("no .d file given (was nothing compiled?)")
    return spdk, fork, label, groups


def read_deps(path):
    """Every file named in a make dependency file (targets of -MP included)."""
    with open(path, encoding="utf-8", errors="surrogateescape") as f:
        text = f.read().replace("\\\n", " ")
    deps = []
    for line in text.split("\n"):
        line = line.strip()
        if not line:
            continue
        m = TARGET.match(line)
        rest = line[m.end():] if m else line
        if m and line.endswith(":") and not rest.strip():
            # an -MP phony target "header.h:": the header itself
            deps.append(m.group(1).strip())
            continue
        deps.extend(t for t in rest.split() if t != "\\")
    return deps


def main():
    spdk, fork, label, groups = parse_args(sys.argv[1:])
    spdk_real = os.path.realpath(spdk)
    fork_real = os.path.realpath(fork)
    bad = []
    nfiles = 0
    ndeps = 0
    fork_used = set()
    for cdir, dfile in groups:
        if not os.path.isfile(dfile):
            print("fork-guard: no such dependency file: %s" % dfile)
            return 2
        deps = read_deps(dfile)
        if not deps:
            print("fork-guard: %s names no dependency (broken .d file?)" % dfile)
            return 2
        nfiles += 1
        base = cdir if cdir is not None else os.path.dirname(os.path.abspath(dfile))
        missing = []
        for dep in sorted(set(deps)):
            path = dep if os.path.isabs(dep) else os.path.join(base, dep)
            if not os.path.exists(path):
                missing.append(path)
                continue
            real = os.path.realpath(path)
            ndeps += 1
            if real.startswith(fork_real + os.sep):
                fork_used.add(os.path.relpath(real, fork_real))
                continue
            if not real.startswith(spdk_real + os.sep):
                continue
            rel = os.path.relpath(real, spdk_real)
            alt = None
            if rel.startswith("build/include/"):
                alt = "include/" + rel[len("build/include/"):]
            for cand in (rel, alt):
                if cand and os.path.exists(os.path.join(fork_real, cand)):
                    bad.append((dfile, rel, cand))
                    break
        if missing:
            for path in missing[:5]:
                print("fork-guard: %s: dependency %s does not exist (wrong -C?)" % (dfile, path))
            if len(missing) > 5:
                print("fork-guard: %s: %d more dependencies do not exist" % (dfile, len(missing) - 5))
            return 2
    name = label or "%d dependency file(s)" % nfiles
    if bad:
        for dfile, rel, cand in bad:
            print("GUARD: %s depends on stock %s, which the fork also has (blobstore/spdk/%s)"
                  % (os.path.basename(dfile), rel, cand))
        print("guard: %s: FAILED: %d stock file(s) that the fork replaces" % (name, len(bad)))
        return 1
    print("guard: %s: clean (%d .d file(s), %d dependencies, %d of them fork files)"
          % (name, nfiles, ndeps, len(fork_used)))
    return 0


if __name__ == "__main__":
    sys.exit(main())
