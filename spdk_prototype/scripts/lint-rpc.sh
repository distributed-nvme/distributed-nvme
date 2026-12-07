#!/usr/bin/env bash
# SPDX-License-Identifier: MIT
# Copyright (c) 2026 dnv authors
#
# SPDK's RPC consistency lints, run on the fork (plan 5.4, the second way; "make lint-rpc").
#
#   scripts/lint-rpc.sh --spdk-dir DIR --fork-dir DIR --out-dir DIR [--expect HEADER]
#
# Builds OUT_DIR/overlay, a small SPDK-shaped tree: real copies of SPDK's scripts/genrpc.py,
# scripts/rpc.py, python/, include/spdk_internal/rpc_autogen.h.jinja2, doc/jsonrpc.md.jinja2,
# schema/schema.yaml and every lib/**/*rpc.c and module/**/*rpc.c, with the fork's files of the
# same paths laid over them (schema, documentation template, Python CLI, *rpc.c). Copies, not
# links: genrpc.py finds its tree through its own resolved path. Then runs, in the overlay,
#   genrpc.py --rpcs   SPDK's lints (the schema against the Python CLI, the C registrations and
#                      the documentation examples), then the C decoders;
#   genrpc.py --doc    the same lints, then the RPC documentation, whose examples are run through
#                      the fork's Python CLI (dry run).
# With --expect, the generated header must be byte-identical to HEADER (the build's). Run it after
# changing the fork's schema, CLI or RPC code. Writes only into OUT_DIR; python3 -B, so no .pyc
# files anywhere. Never starts an SPDK program.
set -euo pipefail

spdk= fork= out= expect=
while [ $# -gt 0 ]; do
	case "$1" in
	--spdk-dir) spdk=$2; shift 2 ;;
	--fork-dir) fork=$2; shift 2 ;;
	--out-dir) out=$2; shift 2 ;;
	--expect) expect=$2; shift 2 ;;
	-h | --help) sed -n '5,/^[^#]/{/^#/p}' "$0" | sed 's/^# \{0,1\}//'; exit 0 ;;
	*) echo "lint-rpc: unknown argument $1" >&2; exit 2 ;;
	esac
done
[ -n "$spdk" ] && [ -n "$fork" ] && [ -n "$out" ] || { echo "lint-rpc: --spdk-dir, --fork-dir and --out-dir are required" >&2; exit 2; }
[ -f "$spdk/scripts/genrpc.py" ] || { echo "lint-rpc: $spdk has no scripts/genrpc.py" >&2; exit 2; }
[ -f "$fork/schema/schema.yaml" ] || { echo "lint-rpc: $fork has no schema/schema.yaml" >&2; exit 2; }

mkdir -p "$out"
out=$(cd "$out" && pwd)
ov=$out/overlay
rm -rf -- "$ov"
mkdir -p "$ov/scripts" "$ov/include/spdk_internal" "$ov/doc" "$ov/schema"

# SPDK's side
cp "$spdk/scripts/genrpc.py" "$spdk/scripts/rpc.py" "$ov/scripts/"
rsync -a --exclude __pycache__ --exclude '*.pyc' "$spdk/python/" "$ov/python/"
cp "$spdk/include/spdk_internal/rpc_autogen.h.jinja2" "$ov/include/spdk_internal/"
cp "$spdk/doc/jsonrpc.md.jinja2" "$ov/doc/"
cp "$spdk/schema/schema.yaml" "$ov/schema/"
(cd "$spdk" && find lib module -name '*rpc.c' -print0 | xargs -0 cp --parents -t "$ov")
n_stock=$(cd "$ov" && find lib module -name '*rpc.c' | wc -l)

# the fork's side, over it
over=()
for f in schema/schema.yaml doc/jsonrpc.md.jinja2; do
	cp "$fork/$f" "$ov/$f"
	over+=("$f")
done
while IFS= read -r -d '' f; do
	f=${f#./}
	mkdir -p "$ov/$(dirname "$f")"
	cp "$fork/$f" "$ov/$f"
	over+=("$f")
done < <(cd "$fork" && find ./python -type f -name '*.py' -print0 2> /dev/null;
	cd "$fork" && find ./lib ./module -name '*rpc.c' -print0 2> /dev/null)

echo "lint-rpc: overlay $ov"
echo "  from SPDK: genrpc.py, rpc.py, python/, the templates, $n_stock *rpc.c files"
echo "  from the fork: ${over[*]}"

echo "lint-rpc: genrpc.py --rpcs (SPDK's lints, then the decoders)"
python3 -B "$ov/scripts/genrpc.py" --schema "$ov/schema/schema.yaml" --rpcs > "$out/rpc_autogen.h"
echo "  lints pass; header $out/rpc_autogen.h, SHA-256 $(sha256sum < "$out/rpc_autogen.h" | cut -d' ' -f1)"

echo "lint-rpc: genrpc.py --doc (SPDK's lints, then the documentation with its examples)"
python3 -B "$ov/scripts/genrpc.py" --schema "$ov/schema/schema.yaml" --doc > "$out/jsonrpc.md"
echo "  lints pass; documentation $out/jsonrpc.md ($(wc -l < "$out/jsonrpc.md") lines)"

methods=$(python3 -B -c 'import sys, yaml; print(len(yaml.safe_load(open(sys.argv[1], encoding="utf-8"))["methods"]))' "$ov/schema/schema.yaml")
echo "  the fork's schema has $methods RPC methods"

if [ -n "$expect" ]; then
	if cmp -s "$out/rpc_autogen.h" "$expect"; then
		echo "lint-rpc: the overlay's header is identical to $expect"
	else
		echo "lint-rpc: FAIL: the overlay's header differs from $expect" >&2
		exit 1
	fi
fi
echo "lint-rpc: ok"
