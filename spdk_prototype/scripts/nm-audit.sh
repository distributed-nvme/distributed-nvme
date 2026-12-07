#!/usr/bin/env bash
# SPDX-License-Identifier: MIT
# Copyright (c) 2026 dnv authors
#
# The nm audit (plan 5.9): which lvol stack is inside a binary.
#
#   scripts/nm-audit.sh fork|stock FILE...
#
# For each FILE, one line:
#   - not an ELF file, or no definition of spdk_bs_init: "<file>: no lvol stack" (passes);
#   - otherwise it MUST define spdk_bs_init exactly once, and spdk_bs_set_abandoned (which exists
#     only in the fork) exactly once for "fork", not at all for "stock".
# A successful link already rules out a mix of both stacks; this catches the silent fall-back to
# the stock stack when the -L order is wrong, or a stock binary under a fork label.
# Exit status: 0 when every file passes, 1 when one fails or is missing, 2 on bad usage.
# Uses nm from binutils ($NM overrides).
set -u

NM=${NM:-nm}

usage() { sed -n '5,/^[^#]/{/^#/p}' "$0" | sed 's/^# \{0,1\}//' >&2; exit 2; }

[ $# -ge 2 ] || usage
want=$1
shift
case "$want" in
fork) want_aband=1 ;;
stock) want_aband=0 ;;
*) usage ;;
esac
command -v "$NM" > /dev/null || { echo "nm-audit: $NM not found (install binutils)" >&2; exit 2; }

fail=0
for f in "$@"; do
	if [ ! -f "$f" ]; then
		echo "$f: FAIL: no such file"
		fail=1
		continue
	fi
	magic=$(head -c 4 "$f" | od -An -tx1 | tr -d ' \n')
	if [ "$magic" != 7f454c46 ]; then
		echo "$f: no lvol stack"
		continue
	fi
	syms=$("$NM" "$f" 2> /dev/null)
	if [ -z "$syms" ]; then
		# no static symbol table (stripped): look at the dynamic one
		syms=$("$NM" -D "$f" 2> /dev/null)
	fi
	read -r init aband < <(printf '%s\n' "$syms" |
		awk '/ [Tt] spdk_bs_init$/ { i++ } / [Tt] spdk_bs_set_abandoned$/ { a++ } END { print i + 0, a + 0 }')
	if [ "$init" = 0 ]; then
		echo "$f: no lvol stack"
		continue
	fi
	if [ "$init" = 1 ] && [ "$aband" = "$want_aband" ]; then
		echo "$f: $want lvol stack (spdk_bs_init=$init spdk_bs_set_abandoned=$aband)"
	else
		echo "$f: FAIL: expected the $want lvol stack, found spdk_bs_init=$init spdk_bs_set_abandoned=$aband"
		fail=1
	fi
done
exit $fail
