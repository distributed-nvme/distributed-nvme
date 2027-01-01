#!/usr/bin/env bash
# SPDX-License-Identifier: MIT
# Copyright (c) 2026 dnv authors
#
# The notices of the code that dnv_tgt links statically, which the release archive carries.
#
#   scripts/gen-notices.sh SPDK_DIR SPDK_LIBS DPDK_LIBS
#
# Prints the file THIRD_PARTY_NOTICES on stdout: a header that says what the file covers, then
# one part for each body of code linked into dnv_tgt, in this order, with its name, its version
# and its license files copied whole from the SPDK tree SPDK_DIR:
#   - SPDK (VERSION), with dnv's fork of lib/blob, lib/lvol and module/bdev/lvol: LICENSE,
#     licenses/bsd-3-clause.txt, licenses/bsd-2-clause.txt;
#   - DPDK (dpdk/VERSION): dpdk/license/README, dpdk/license/bsd-3-clause.txt,
#     dpdk/license/exceptions.txt;
#   - ISA-L (the first word of isa-l/Release_notes.txt): isa-l/LICENSE.
# SPDK and DPDK keep their copyright notices in the header of each source file, not in a license
# file, so their parts end with the copyright notices of the C sources and headers (*.c, *.h)
# under these folders, which each part lists:
#   - SPDK: include/, and the folder of each library of SPDK_LIBS, the names of the product
#     build's SPDK libraries as in -lspdk_<name> (the folder under lib/ or module/ whose Makefile
#     sets LIBNAME to the name; the fork's lib/blob, lib/lvol and module/bdev/lvol keep the
#     notices of SPDK's files);
#   - DPDK: dpdk/config/, dpdk/kernel/linux/ (the kernel's interface headers DPDK takes), and
#     the folder of each library of DPDK_LIBS, the names of SPDK's DPDK libraries as in
#     -lrte_<name> (dpdk/lib/<name>, or dpdk/drivers/<class>/<rest> for a name <class>_<rest>).
# A notice is a comment's line that starts with "Copyright", without the comment's marker; a
# notice that names years alone takes the next line, its holder, and a notice followed by a line
# "All rights reserved." alone takes that line. Each notice is printed once, sorted bytewise.
# A file is named by its path in the SPDK tree. The script adds nothing that differs between two
# runs over one tree, no date and no path of SPDK_DIR; the dates inside a copied text stay. It
# reads every file before it prints, so a failed run prints nothing. "make notices" writes the
# tracked THIRD_PARTY_NOTICES with it, and "make check-notices" compares a fresh run with that
# file (README.md, section 11).
#
# Exit status: 0 on success; 1 when a file it names is missing, empty or unreadable, a version
# is empty, a library's name gives no folder or more than one, or a project's sources give no
# notice; 2 on bad usage.

set -euo pipefail
shopt -s inherit_errexit
export LC_ALL=C

prog=${0##*/}

usage() {
    echo "usage: $prog SPDK_DIR SPDK_LIBS DPDK_LIBS" >&2
    exit 2
}
if [[ $# -ne 3 || -z $1 || $1 == -* ]]; then
    usage
fi
spdk=$1
read -r -a spdk_libs <<<"$2"
read -r -a dpdk_libs <<<"$3"
if [[ ${#spdk_libs[@]} -eq 0 || ${#dpdk_libs[@]} -eq 0 ]]; then
    usage
fi
if [[ ! -d $spdk ]]; then
    echo "$prog: $spdk is not a directory" >&2
    exit 1
fi

# need <path in the tree>: fails unless the file is there, readable and not empty.
need() {
    if [[ ! -f $spdk/$1 || ! -r $spdk/$1 || ! -s $spdk/$1 ]]; then
        echo "$prog: $1 is missing or empty in $spdk" >&2
        exit 1
    fi
}

# version <path in the tree>: the first word of the file's first line.
version() {
    local v
    need "$1"
    v=$(head -n 1 "$spdk/$1" | awk '{ print $1; exit }')
    if [[ -z $v ]]; then
        echo "$prog: $1 in $spdk gives no version" >&2
        exit 1
    fi
    printf '%s' "$v"
}

# one <library> <folder>...: the one folder found for the library, or a failure.
one() {
    local lib=$1
    shift
    if [[ $# -ne 1 ]]; then
        echo "$prog: library $lib gives ${#}, not 1, folders in $spdk${1:+: $*}" >&2
        exit 1
    fi
    printf '%s\n' "$1"
}

# spdk_folder <name>: the folder of SPDK's tree whose Makefile builds libspdk_<name>.
spdk_folder() {
    local found
    if [[ ! $1 =~ ^[a-z0-9_]+$ ]]; then
        echo "$prog: $1 is no SPDK library name" >&2
        exit 1
    fi
    mapfile -t found < <(cd "$spdk" && grep -rlxE --include=Makefile \
        "LIBNAME[[:space:]]*:?=[[:space:]]*$1[[:space:]]*" lib module | sort)
    one "spdk_$1" "${found[@]%/Makefile}"
}

# dpdk_folder <name>: the folder of DPDK's tree that builds librte_<name>.
dpdk_folder() {
    local found=() class
    if [[ ! $1 =~ ^[a-z0-9_]+$ ]]; then
        echo "$prog: $1 is no DPDK library name" >&2
        exit 1
    fi
    if [[ -d $spdk/dpdk/lib/$1 ]]; then
        found+=("dpdk/lib/$1")
    fi
    for class in "$spdk"/dpdk/drivers/*/; do
        class=${class%/}
        class=${class##*/}
        if [[ $1 == "${class}_"?* && -d $spdk/dpdk/drivers/$class/${1#"${class}_"} ]]; then
            found+=("dpdk/drivers/$class/${1#"${class}_"}")
        fi
    done
    one "rte_$1" "${found[@]}"
}

# The notices of one C source or header (see the head of this file): the comment's marker, the
# end of a comment and the blanks at either end are cut; "orphan" is a notice that names years
# alone and waits for its holder, "held" one that may take a line "All rights reserved.".
# shellcheck disable=SC2016 # an awk program: its $0 is awk's
notice_awk='
function strip(s) {
    sub(/[ \t]*\*+\/.*$/, "", s)
    sub(/^[ \t]*(\/\*+|\*+|\/\/+)?[ \t]*/, "", s)
    sub(/[ \t\r]+$/, "", s)
    return s
}
function put(s) {
    if (s != "")
        print s
}
function flush() {
    put(held)
    put(orphan)
    held = ""
    orphan = ""
}
FNR == 1 { flush() }
{ line = strip($0) }
line ~ /^Copyright/ {
    rest = line
    sub(/^Copyright[ \t]*(\([Cc]\))?/, "", rest)
    if (rest ~ /[A-Za-z]/) {
        put(held)
        held = line
    } else {
        put(orphan)
        orphan = line
    }
    next
}
orphan != "" && line != "" {
    put(orphan " " line)
    orphan = ""
    put(held)
    held = ""
    next
}
held != "" && tolower(line) ~ /^all rights reserved\.?$/ && tolower(held) !~ /all rights reserved/ {
    put(held " " line)
    held = ""
    next
}
{ flush() }
END { flush() }
'

# notices <what> <folder>...: the notices of the C sources and headers under the folders, one
# per line, sorted, each once; fails when there is none.
notices() {
    local what=$1 out f
    shift
    for f in "$@"; do
        if [[ ! -d $spdk/$f ]]; then
            echo "$prog: $f is not a directory in $spdk" >&2
            exit 1
        fi
    done
    # Each folder as ./<folder>, so that no path reads as an awk assignment.
    out=$(cd "$spdk" && find "${@/#/./}" -type f \( -name '*.c' -o -name '*.h' \) -print0 |
        xargs -0 -r awk "$notice_awk" | sort -u)
    if [[ -z $out ]]; then
        echo "$prog: the sources of $what in $spdk give no copyright notice" >&2
        exit 1
    fi
    printf '%s\n' "$out"
}

spdk_files=(LICENSE licenses/bsd-3-clause.txt licenses/bsd-2-clause.txt)
dpdk_files=(dpdk/license/README dpdk/license/bsd-3-clause.txt dpdk/license/exceptions.txt)
isal_files=(isa-l/LICENSE)
for f in "${spdk_files[@]}" "${dpdk_files[@]}" "${isal_files[@]}"; do
    need "$f"
done
spdk_version=$(version VERSION)
dpdk_version=$(version dpdk/VERSION)
isal_version=$(version isa-l/Release_notes.txt)

spdk_folders=(include)
for l in "${spdk_libs[@]}"; do
    spdk_folders+=("$(spdk_folder "$l")")
done
mapfile -t spdk_folders < <(printf '%s\n' "${spdk_folders[@]}" | sort -u)
dpdk_folders=(dpdk/config dpdk/kernel/linux)
for l in "${dpdk_libs[@]}"; do
    dpdk_folders+=("$(dpdk_folder "$l")")
done
mapfile -t dpdk_folders < <(printf '%s\n' "${dpdk_folders[@]}" | sort -u)
spdk_notices=$(notices SPDK "${spdk_folders[@]}")
dpdk_notices=$(notices DPDK "${dpdk_folders[@]}")

rule='========================================================================'
line='------------------------------------------------------------------------'

# heading <title>: the heading of a part's section.
heading() {
    printf '\n%s\n%s\n%s\n\n' "$line" "$1" "$line"
}

# part <title> <note> <file>...: one part of the file, its license files copied whole.
part() {
    local title=$1 note=$2 f
    shift 2
    printf '\n\n%s\n%s\n%s\n' "$rule" "$title" "$rule"
    if [[ -n $note ]]; then
        printf '\n%s\n' "$note"
    fi
    for f in "$@"; do
        heading "$f"
        cat "$spdk/$f"
        # A text that does not end its last line still ends before the next heading.
        if [[ -n $(tail -c 1 "$spdk/$f") ]]; then
            printf '\n'
        fi
    done
}

# copyrights <project> <notices> <folder>...: the section of a part with the copyright notices
# of the project's source files and the folders they come from.
copyrights() {
    local project=$1 list=$2 folders
    shift 2
    folders=$(printf '%s/, ' "$@")
    folders=${folders%, }
    heading "Copyright notices of the source files"
    printf '%s\n' "The copyright notices of $project's C sources and headers under these folders of the SPDK tree, each notice once: $folders." |
        fold -s -w 72 | sed 's/[[:space:]]*$//'
    printf '\n%s\n' "$list"
}

notices=$(
    cat <<'EOF'
THIRD-PARTY NOTICES OF dnv_tgt

dnv_tgt, the data plane program of the dnv release archive, links the
code of three other projects statically: SPDK, with dnv's fork of SPDK's
lib/blob, lib/lvol and module/bdev/lvol in place of SPDK's own, whose files
keep SPDK's license and notices; the DPDK that SPDK builds; and ISA-L, the
Intelligent Storage Acceleration Library. Their licenses ask a
distribution in binary form to reproduce their copyright notices, their
conditions and their disclaimer. So this file carries the license files of
each project whole, as the SPDK tree that dnv_tgt is built against holds
them. ISA-L's license file holds its copyright notice. SPDK and DPDK keep
theirs in the header of each source file, so their parts end with the
copyright notices of the source files of the libraries that dnv_tgt links
and of the headers those are built with, each part naming its folders.

This file covers that code alone. dnv's own code is under dnv's LICENSE
file, which the release archive carries beside this file and dnv's source
tree holds at its top. The shared libraries that dnv_tgt takes from the
node at run time are not in the archive, and the Go modules linked into
the archive's Go programs are not covered here.
EOF
    part "SPDK $spdk_version" \
        "With dnv's fork of lib/blob, lib/lvol and module/bdev/lvol." \
        "${spdk_files[@]}"
    copyrights SPDK "$spdk_notices" "${spdk_folders[@]}"
    part "DPDK $dpdk_version" "" "${dpdk_files[@]}"
    copyrights DPDK "$dpdk_notices" "${dpdk_folders[@]}"
    part "ISA-L $isal_version" "" "${isal_files[@]}"
)
printf '%s\n' "$notices"
