#!/usr/bin/env bash
# SPDX-License-Identifier: MIT
# Copyright (c) 2026 dnv authors
#
# The nm audit: which lvol stack is inside a binary, and what a product binary carries.
#
#   scripts/nm-audit.sh fork|stock FILE...
#   scripts/nm-audit.sh product [--modules LIST] [--present LIST] [--absent LIST]
#                               [--count PREFIX=N]... FILE...
#
# fork|stock: for each FILE, one line:
#   - not an ELF file, or no definition of spdk_bs_init: "<file>: no lvol stack" (passes);
#   - otherwise it MUST define spdk_bs_init exactly once, and spdk_bs_set_abandoned (which exists
#     only in the fork) exactly once for "fork", not at all for "stock".
# A successful link already rules out a mix of both stacks; this catches the silent fall-back to
# the stock stack when the -L order is wrong, or a stock binary under a fork label.
#
# product: the fork rule above (a FILE without an lvol stack fails), then the product's rules over
# the RPC registration constructors (rpc_register_<function>, SPDK_RPC_REGISTER) and the bdev
# module constructors (_spdk_bdev_module_register_<name>, SPDK_BDEV_MODULE_REGISTER) that nm finds:
#   --modules LIST    the registered bdev modules are exactly these names
#   --present LIST    each of these RPC functions is registered
#   --absent LIST     no registered RPC function starts with one of these prefixes
#   --count PREFIX=N  exactly N registered RPC functions start with PREFIX
# A LIST is one argument of names separated by blanks. Each finding is one line
# "<file>: FAIL: <rule>: ..." with <rule> one of: modules, present, absent <prefix>,
# count <prefix>; the Makefile's negative controls look for these.
#
# Exit status: 0 when every file passes, 1 when one fails or is missing, 2 on bad usage.
# Uses nm from binutils ($NM overrides).
set -u

NM=${NM:-nm}

usage() { sed -n '5,/^[^#]/{/^#/p}' "$0" | sed 's/^# \{0,1\}//' >&2; exit 2; }

[ $# -ge 2 ] || usage
want=$1
shift
product=0
case "$want" in
fork) want_aband=1 ;;
stock) want_aband=0 ;;
product) want=fork want_aband=1 product=1 ;;
*) usage ;;
esac

modules= present= absent= counts=() modules_given=0
if [ $product = 1 ]; then
	while [ $# -gt 0 ]; do
		case "$1" in
		--modules) [ $# -ge 2 ] || usage; modules=$2 modules_given=1; shift 2 ;;
		--present) [ $# -ge 2 ] || usage; present="$present $2"; shift 2 ;;
		--absent) [ $# -ge 2 ] || usage; absent="$absent $2"; shift 2 ;;
		--count)
			[ $# -ge 2 ] || usage
			case "$2" in
			?*=[0-9]*) [ -z "$(printf '%s' "${2#*=}" | tr -d 0-9)" ] || usage ;;
			*) usage ;;
			esac
			counts+=("$2")
			shift 2
			;;
		--) shift; break ;;
		-*) usage ;;
		*) break ;;
		esac
	done
	[ $# -ge 1 ] || usage
fi
command -v "$NM" > /dev/null || { echo "nm-audit: $NM not found (install binutils)" >&2; exit 2; }

# words LIST: the names of a LIST, one per line, sorted, without repeats
words() { printf '%s\n' $1 | sed '/^$/d' | LC_ALL=C sort -u; }

# product_rules FILE SYMS: the product's rules; prints a line per finding, returns 1 on one
product_rules() {
	local f=$1 syms=$2 rpcs mods bad=0 p spec n got extra missing
	rpcs=$(printf '%s\n' "$syms" | sed -n 's/.* rpc_register_\(.*\)$/\1/p' | LC_ALL=C sort -u)
	mods=$(printf '%s\n' "$syms" | sed -n 's/.* [Tt] _spdk_bdev_module_register_\(.*\)$/\1/p' | LC_ALL=C sort -u)
	if [ $modules_given = 1 ]; then
		extra=$(LC_ALL=C comm -13 <(words "$modules") <(printf '%s\n' "$mods" | sed '/^$/d') | tr '\n' ' ')
		missing=$(LC_ALL=C comm -23 <(words "$modules") <(printf '%s\n' "$mods" | sed '/^$/d') | tr '\n' ' ')
		[ -z "$extra" ] || { echo "$f: FAIL: modules: bdev modules beyond the list: ${extra% }"; bad=1; }
		[ -z "$missing" ] || { echo "$f: FAIL: modules: bdev modules missing: ${missing% }"; bad=1; }
	fi
	missing=$(LC_ALL=C comm -23 <(words "$present") <(printf '%s\n' "$rpcs" | sed '/^$/d') | tr '\n' ' ')
	[ -z "$missing" ] || { echo "$f: FAIL: present: RPC registrations missing: ${missing% }"; bad=1; }
	for p in $(words "$absent"); do
		got=$(printf '%s\n' "$rpcs" | awk -v p="$p" 'index($0, p) == 1' | tr '\n' ' ')
		[ -z "$got" ] || { echo "$f: FAIL: absent $p: ${got% }"; bad=1; }
	done
	for spec in ${counts[@]+"${counts[@]}"}; do
		p=${spec%=*} n=${spec##*=}
		got=$(printf '%s\n' "$rpcs" | awk -v p="$p" 'index($0, p) == 1' | grep -c . || true)
		[ "$got" -eq "$n" ] || { echo "$f: FAIL: count $p: $got RPC registrations, expected $n"; bad=1; }
	done
	if [ $bad = 0 ]; then
		echo "$f: product: $(printf '%s\n' "$rpcs" | grep -c . || true) RPC registrations, bdev modules" \
			"$(printf '%s\n' "$mods" | tr '\n' ' ' | sed 's/ $//'); every rule passes"
	fi
	return $bad
}

fail=0
for f in "$@"; do
	if [ ! -f "$f" ]; then
		echo "$f: FAIL: no such file"
		fail=1
		continue
	fi
	magic=$(head -c 4 "$f" | od -An -tx1 | tr -d ' \n')
	if [ "$magic" != 7f454c46 ]; then
		if [ $product = 1 ]; then echo "$f: FAIL: not an ELF file"; fail=1; else echo "$f: no lvol stack"; fi
		continue
	fi
	syms=$("$NM" "$f" 2> /dev/null)
	if [ -z "$syms" ]; then
		# no static symbol table (stripped): look at the dynamic one
		syms=$("$NM" -D "$f" 2> /dev/null)
	fi
	read -r init aband < <(printf '%s\n' "$syms" |
		awk '/ [Tt] spdk_bs_init$/ { i++ } / [Tt] spdk_bs_set_abandoned$/ { a++ } END { print i + 0, a + 0 }')
	if [ "$init" = 0 ] && [ $product = 0 ]; then
		echo "$f: no lvol stack"
		continue
	fi
	if [ "$init" = 1 ] && [ "$aband" = "$want_aband" ]; then
		echo "$f: $want lvol stack (spdk_bs_init=$init spdk_bs_set_abandoned=$aband)"
	else
		echo "$f: FAIL: expected the $want lvol stack, found spdk_bs_init=$init spdk_bs_set_abandoned=$aband"
		fail=1
	fi
	if [ $product = 1 ]; then
		product_rules "$f" "$syms" || fail=1
	fi
done
exit $fail
