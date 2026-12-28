#!/usr/bin/env bash
# The release's check of the dnv_tgt it ships: `make release` runs it on
# DNV_TGT before it builds anything, and stops on a refusal. The check
# reads the file and never runs it: dnv_tgt is an SPDK program, which runs
# only on a node.
#
#   scripts/check_release_tgt.sh [--dirty-ok] <dnv_tgt> <library>...
#
# It refuses a dnv_tgt that is
#   - missing, or not a regular file;
#   - no x86-64 ELF executable (the archive is for Linux x64);
#   - not the product build: its symbol table must hold the handler of
#     dnv_tgt_get_info, which every dnv_tgt carries, and no handler of the
#     dnvtest RPCs, which only the test build carries; a file without a
#     symbol table cannot be told apart and is refused too (the full audit
#     of the product build is dataplane/'s, make -C dataplane check-product);
#   - linked to a runtime library whose name, the part before ".so", is
#     not one of the <library> arguments, the release's list (DNV_TGT_LIBS
#     in the Makefile), so that the list the release documents is the one
#     the binary needs;
#   - given a RUNPATH or an RPATH, which would make a node look for its
#     libraries in folders of the machine that built it;
#   - not built from the release's tree as it is: dnv_tgt carries its
#     version, DNV_TGT_VERSION, which dataplane/Makefile takes from
#     `git describe --tags --always --dirty` of the tree it builds in, every
#     character other than a letter, a digit or one of ._+- made "_"; the
#     check works the same string out for the tree that holds this script
#     and refuses a dnv_tgt that does not carry it as one whole
#     NUL-terminated string, so that the dnv_tgt the archive ships answers,
#     in dnv_tgt_get_info, the version of the commit its Go programs come
#     from;
#   - built from a tree with changes to tracked files, whose version ends
#     in "-dirty", unless --dirty-ok is given; make release gives it when
#     VERSION is given on its command line, the override that lets it build
#     from such a tree.
# On a pass it prints the version and the libraries the file needs. A
# refusal is one line on stderr and exit 1; a wrong call is exit 2. readelf
# and nm come from binutils; the tree's version comes from git.

set -u

die() {
	echo "make release: $*" >&2
	exit 1
}

dirty_ok=
if [ "${1-}" = --dirty-ok ]; then
	dirty_ok=1
	shift
fi
if [ "$#" -lt 2 ]; then
	echo "usage: $0 [--dirty-ok] <dnv_tgt> <library>..." >&2
	exit 2
fi
tgt=$1
shift

build_hint="build the product dnv_tgt with make dataplane-release (after dataplane/scripts/bootstrap.sh --release-only), or name it with DNV_TGT=<file>"

[ -e "$tgt" ] || die "no dnv_tgt at $tgt (DNV_TGT): $build_hint"
[ -f "$tgt" ] || die "$tgt (DNV_TGT) is not a regular file: $build_hint"
for tool in readelf nm; do
	command -v "$tool" > /dev/null || die "$tool is not on the PATH: the check of $tgt needs binutils"
done
command -v git > /dev/null || die "git is not on the PATH: the check of $tgt needs it for the tree's version"

# The C locale keeps readelf's and nm's words as this file matches them.
export LC_ALL=C

header=$(readelf -h -- "$tgt" 2> /dev/null) || die "$tgt (DNV_TGT) is no ELF file: $build_hint"
grep -Eq '^ *Class: +ELF64$' <<< "$header" &&
	grep -Eq '^ *Machine: +Advanced Micro Devices X86-64$' <<< "$header" &&
	grep -Eq '^ *Type: +(EXEC|DYN) ' <<< "$header" ||
	die "$tgt (DNV_TGT) is no x86-64 ELF executable: $build_hint"

# nm prints the symbols of the static symbol table, which make
# dataplane-release keeps; a stripped file has none and nm says so.
syms=$(nm -- "$tgt" 2> /dev/null) && [ -n "$syms" ] ||
	die "$tgt (DNV_TGT) has no symbol table, so the check cannot tell the product build from the test build: $build_hint"
grep -Eq '^[0-9a-f]+ [tT] rpc_dnv_tgt_get_info$' <<< "$syms" ||
	die "$tgt (DNV_TGT) is no dnv_tgt: it has no handler of dnv_tgt_get_info"
if grep -Eq '^[0-9a-f]+ [tT] rpc_dnvtest_' <<< "$syms"; then
	die "$tgt (DNV_TGT) is the test build of dnv_tgt (it carries the dnvtest RPCs); the release ships the product build: $build_hint"
fi

dyn=$(readelf -d -- "$tgt" 2> /dev/null) || die "readelf cannot read the dynamic section of $tgt"
path=$(sed -n 's/.*(\(RUNPATH\|RPATH\)).*\[\(.*\)\]$/\1 \2/p' <<< "$dyn")
[ -z "$path" ] || die "$tgt (DNV_TGT) carries $path: a node would look for its libraries in folders of the machine that built it"
needed=$(sed -n 's/.*(NEEDED).*\[\(.*\)\]$/\1/p' <<< "$dyn")
for lib in $needed; do
	name=${lib%%.so*}
	ok=
	for allowed in "$@"; do
		if [ "$name" = "$allowed" ]; then
			ok=1
			break
		fi
	done
	[ -n "$ok" ] || die "$tgt (DNV_TGT) needs $lib, which is not among the release's runtime libraries (DNV_TGT_LIBS in the Makefile): $*"
done

# The tree's version, worked out as dataplane/Makefile works out the one it
# links in (APP_VERSION there).
root=$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")/.." && pwd) || die "cannot find the tree that holds $0"
described=$(git -C "$root" describe --tags --always --dirty 2> /dev/null | head -n 1)
[ -n "$described" ] || die "git cannot describe $root, so the check cannot tell which tree built $tgt"
want=$(printf '%s' "$described" | tr -c 'A-Za-z0-9._+-' '_')
rebuild_hint="link the tree's dnv_tgt with make dataplane-release, which builds it with the tree's version, or name another with DNV_TGT=<file>"

# carries reports whether the file holds the string $1 as one whole
# record, grep -z splitting the file at its NULs, as a C string is stored.
carries() {
	grep -aqzxF -- "$1" "$tgt"
}
if ! carries "$want"; then
	case $want in
	*-dirty)
		carries "${want%-dirty}" &&
			die "$tgt (DNV_TGT) was built from this commit without the changes to tracked files the tree has (it carries the version ${want%-dirty}, the tree is $want): $rebuild_hint"
		;;
	*)
		carries "$want-dirty" &&
			die "$tgt (DNV_TGT) was built from this commit with changes to tracked files (it carries the version $want-dirty), not from the tree as it is ($want): $rebuild_hint"
		;;
	esac
	die "$tgt (DNV_TGT) was not built from this tree: it does not carry the tree's version $want (git describe --tags --always --dirty): another commit built it, or this one under other tags: $rebuild_hint"
fi
case $want in
*-dirty)
	[ -n "$dirty_ok" ] ||
		die "$tgt (DNV_TGT) and the tree carry the version $want: the tree has changes to tracked files; commit or stash them and link dnv_tgt again with make dataplane-release, or pass VERSION=<version> to make release"
	;;
esac

echo "  check $tgt: the product dnv_tgt of version $want, x86-64; it needs" $needed
