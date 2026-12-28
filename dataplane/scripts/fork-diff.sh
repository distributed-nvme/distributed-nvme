#!/usr/bin/env bash
# SPDX-License-Identifier: MIT
# Copyright (c) 2026 dnv authors
#
# The fork's difference from upstream SPDK: every file under blobstore/spdk/ against the file of
# the same path in an unmodified SPDK tree.
#
#   scripts/fork-diff.sh [--stat] [--spdk-dir DIR]
#
#   --stat          only a summary: one line per changed file (its path, "(new)" for a file that
#                   upstream lacks, the lines added and removed), then a total line
#                   "N files changed, I insertions(+), D deletions(-)"
#   --spdk-dir DIR  the SPDK tree to compare with (default: $SPDK_DIR, else spdk-26.09/ in this
#                   folder, the tree scripts/bootstrap.sh makes; a relative DIR is taken from the
#                   current directory)
#
# Without --stat, a unified diff (diff -u) per changed file, in path order, each after a line
# "diff -u OLD NEW". Paths are relative to the SPDK tree: a/lib/blob/blobstore.c is upstream's
# file, b/lib/blob/blobstore.c the fork's; a file that upstream lacks is new, against /dev/null.
# The output applies to a copy of the SPDK tree with "patch -p1" (the executable bit is not part
# of it). Files identical to upstream are not shown.
#
# The diff is the smallest one (diff --minimal): its lines added and removed are those of
# "git diff --minimal --numstat"; git's default diff can count more in a large file.
#
# Reads the files on disk, so a change not yet committed counts; uses no git. The build writes
# outside the fork, so every file under blobstore/spdk/ is the fork's, except Python's caches
# (__pycache__/, *.pyc), which git ignores and this script skips. Warns when the SPDK tree's
# VERSION does not say 26.09. Never starts an SPDK program.
# Exit status: 0 whether or not there are differences (it is a report), 1 when the SPDK tree is
# missing or a file cannot be compared, 2 on wrong use.
set -euo pipefail

. "$(dirname "${BASH_SOURCE[0]}")/lib/common.sh"

usage() { sed -n '5,/^[^#]/{/^#/p}' "$0" | sed 's/^# \{0,1\}//'; }
bad_use() {
	printf '%s: %s\n' "$DNV_PROG" "$*" >&2
	usage >&2
	exit 2
}

stat=0
spdk=${SPDK_DIR:-$DNV_ROOT/spdk-26.09}
while [ $# -gt 0 ]; do
	case "$1" in
	--stat) stat=1; shift ;;
	--spdk-dir)
		[ $# -ge 2 ] || bad_use "--spdk-dir needs a directory"
		spdk=$2
		shift 2
		;;
	--spdk-dir=*) spdk=${1#--spdk-dir=}; shift ;;
	-h | --help) usage; exit 0 ;;
	*) bad_use "unknown argument '$1'" ;;
	esac
done
[ -n "$spdk" ] || bad_use "the SPDK directory is empty"

fork=$DNV_ROOT/blobstore/spdk
[ -d "$fork" ] || die "no fork in $fork"
[ -d "$spdk" ] || die "no SPDK tree in $spdk: run scripts/bootstrap.sh, or name one with --spdk-dir DIR or SPDK_DIR=DIR"
[ -f "$spdk/include/spdk/version.h" ] || die "$spdk is not an SPDK tree (no include/spdk/version.h)"
version=$(head -n 1 "$spdk/VERSION" 2> /dev/null || true)
case "$version" in
26.09 | 26.09.*) ;;
*) warn "$spdk/VERSION says '${version:-nothing}', not 26.09: the difference is not the fork's alone" ;;
esac

export LC_ALL=C
mapfile -d '' files < <(cd "$fork" && find . -name __pycache__ -prune -o ! -type d ! -name '*.pyc' -printf '%P\0' | sort -z)
[ ${#files[@]} -gt 0 ] || die "no file in $fork"

# A stat line per changed file: "path and notes<TAB>added<TAB>removed"
stats=()
for p in "${files[@]}"; do
	if [ -e "$spdk/$p" ]; then
		old=$spdk/$p old_label=a/$p kind=old note=
	else
		old=/dev/null old_label=/dev/null kind=new note=" (new)"
	fi
	rc=0
	out=$(diff -u --minimal --label "$old_label" --label "b/$p" -- "$old" "$fork/$p") || rc=$?
	[ "$rc" -le 1 ] || die "cannot compare $p (diff exit status $rc)"
	# An empty new file differs from nothing in no line, and is still new.
	[ "$rc" = 1 ] || [ "$kind" = new ] || continue
	if [ "$stat" = 1 ]; then
		# The two header lines come first; a removed line "-- x" reads "--- x" in a hunk.
		read -r added removed < <(printf '%s\n' "$out" |
			awk 'NR > 2 && /^\+/ { a++ } NR > 2 && /^-/ { d++ } END { print a + 0, d + 0 }')
		# diff tells only that two binary files differ ("Binary files ... differ"), not by how much
		[[ $out != "Binary files "* ]] || note+=" (binary)"
		stats+=("$p$note"$'\t'"$added"$'\t'"$removed")
	else
		printf 'diff -u %s b/%s\n' "$old_label" "$p"
		[ -z "$out" ] || printf '%s\n' "$out"
	fi
done

if [ "$stat" = 1 ]; then
	{ [ ${#stats[@]} -eq 0 ] || printf '%s\n' "${stats[@]}"; } | awk -F '\t' '
		{
			path[NR] = $1; add[NR] = "+" $2; del[NR] = "-" $3
			if (length(path[NR]) > w) w = length(path[NR])
			if (length(add[NR]) > wa) wa = length(add[NR])
			if (length(del[NR]) > wd) wd = length(del[NR])
			ta += $2; td += $3
		}
		function n(k, one, many) { return k " " (k == 1 ? one : many) }
		END {
			fmt = " %-" w "s | %" wa "s %" wd "s\n"
			for (i = 1; i <= NR; i++)
				printf fmt, path[i], add[i], del[i]
			printf " %s, %s, %s\n", n(NR, "file changed", "files changed"),
				n(ta + 0, "insertion(+)", "insertions(+)"), n(td + 0, "deletion(-)", "deletions(-)")
		}'
fi
