#!/usr/bin/env bash
# SPDX-License-Identifier: MIT
# Copyright (c) 2026 dnv authors
#
# Assemble test stages: directories shaped like an SPDK tree that hold the binaries of one build and
# the tests. scripts/vm-run.sh copies a stage to the test VM and runs the suites from it.
# `make stage` builds what a stage takes first, among it the Go agents (BUILD_DIR/go/, make agents)
# and the lab's Python message classes (build/pb/, make pb), both made from files of dnv's
# repository around this folder (README.md, rule 6).
#
#   scripts/stage.sh --variant debug|release --spdk-dir DIR --build-dir DIR
#                    [--kinds dnv,spdk,stock] [--name NAME]
#                    [--dnv-tgt FILE [--dnv-tgt-expect fork|stock|auto]]
#
#   --variant         debug or release; must match SPDK_DIR's configuration (CONFIG_DEBUG)
#   --spdk-dir DIR    the unmodified, built SPDK v26.09 tree the build used
#   --build-dir DIR   the BUILD_DIR of that build (bin/dnv_tgt, product/bin/dnv_tgt, spdk/<prog>/<prog>,
#                     mutants/, go/dnv-agent and go/dnv-agent-test)
#   --kinds LIST      stages to assemble, each into BUILD_DIR/stage-<kind> (default: dnv,spdk,stock)
#                       dnv    build/bin/spdk_tgt is dnv_tgt (its test build): the F-suite, the mirror
#                              harness, mutants; the product dnv_tgt in dnv/build/product/bin/dnv_tgt;
#                              the lab and the campaign: the Go agents in bin/, the role start-up
#                              configs in deploy/dnv/, the Python message classes in dnv/build/pb/
#                       spdk   SPDK's own programs linked with the fork: SPDK's four suites
#                       stock  stock SPDK programs and the F-suite scripts: the stock baseline
#   --name NAME       assemble one kind into BUILD_DIR/NAME instead
#   --dnv-tgt FILE    the dnv_tgt of the dnv stage (default BUILD_DIR/bin/dnv_tgt); for example
#                     BUILD_DIR/nofork/bin/dnv_tgt for the WITH_FORK=0 diagnosis stage
#   --dnv-tgt-expect  what the nm audit expects of that dnv_tgt: fork, stock (a WITH_FORK=0
#                     build; such a stage carries no mutants and no product), or auto: what nm finds in it,
#                     written into the stage's label. Default: fork for BUILD_DIR/bin/dnv_tgt,
#                     auto for a file given with --dnv-tgt
#
# The stage's name on the VM and in result folders is "<kind>-<variant>" (with --name:
# NAME without a leading "stage-", plus "-<variant>"). What each kind holds is data:
# scripts/stage-files.txt. Files of the stage itself:
#   DNV_SOURCE         one line: this folder's git tree id (tree=unknown outside git), variant, kind,
#                      for a stage with files of the repository around this folder (source root)
#                      the repository's tree id (repo=), "dirty" when this folder (or then the
#                      repository) had uncommitted changes (the tests print it)
#   dnv/stage.env      name, kind, variant, CPU baseline, ... (read by vm-run.sh and the VM helpers)
#   dnv/MANIFEST.tsv   every file: path, size, SHA-256, and fork|stock|none for ELF files
#   dnv/nm-audit.txt   the output of scripts/nm-audit.sh over every ELF file of the stage
#
# A stage holds no path of the build host (checked for every text file; the debug information
# inside the ELF files of the C build does carry compile paths; the Go agents are built with
# -trimpath) and can be copied anywhere.
#
# Every ELF file of a stage passes scripts/nm-audit.sh with the expectation of the stage kind (fork
# in the dnv and spdk stages, stock in the stock stage; dnv_tgt's from --dnv-tgt-expect), except a
# file whose entry in the list carries audit=fork|stock: the dnv stage's copy of SPDK's stock
# spdk_tgt for the performance kit (perf/README.md) is audited, and labelled in the manifest, as
# stock. Any other non-fork ELF file still fails a dnv stage.
#
# Never starts an SPDK program: binaries are only read here (cp, nm, sha256sum, and ldd, which asks
# the dynamic loader for the library list without running the program).
#
# Environment: DNV_NM_AUDIT overrides the audit script (default scripts/nm-audit.sh; for testing).
set -euo pipefail
export LC_ALL=C

DNV_PROG=stage.sh
# shellcheck source=lib/common.sh
. "$(dirname "${BASH_SOURCE[0]}")/lib/common.sh"

usage() { awk 'NR >= 5 { if (!/^#/) exit; sub(/^# ?/, ""); print }' "$0"; }

variant=
spdk_dir=
build_dir=
kinds=dnv,spdk,stock
name=
dnv_tgt=
dnv_tgt_expect=
while (($#)); do
	case "$1" in
	--variant) variant=${2:?--variant needs a value}; shift ;;
	--spdk-dir) spdk_dir=${2:?--spdk-dir needs a value}; shift ;;
	--build-dir) build_dir=${2:?--build-dir needs a value}; shift ;;
	--kinds) kinds=${2:?--kinds needs a value}; shift ;;
	--name) name=${2:?--name needs a value}; shift ;;
	--dnv-tgt) dnv_tgt=${2:?--dnv-tgt needs a file}; shift ;;
	--dnv-tgt-expect) dnv_tgt_expect=${2:?--dnv-tgt-expect needs fork, stock or auto}; shift ;;
	-h | --help) usage; exit 0 ;;
	*) usage >&2; die "unknown argument '$1'" ;;
	esac
	shift
done

LIST=$DNV_ROOT/scripts/stage-files.txt
FORK=$DNV_ROOT/blobstore/spdk
# dnv's repository around this folder (its parent): the source root of the list (README.md, rule 6)
REPO_ROOT=$(cd "$DNV_ROOT/.." && pwd -P)
NM_AUDIT=${DNV_NM_AUDIT:-$DNV_ROOT/scripts/nm-audit.sh}

# --- arguments --------------------------------------------------------------------------------------
case "$variant" in debug | release) ;; *) die "--variant must be debug or release" ;; esac
[[ -n $spdk_dir && -d $spdk_dir ]] || die "--spdk-dir must name an SPDK tree (got '$spdk_dir')"
[[ -n $build_dir && -d $build_dir ]] || die "--build-dir must name the build directory (got '$build_dir')"
spdk_dir_given=${spdk_dir%/}
build_dir_given=${build_dir%/}
spdk_dir=$(cd "$spdk_dir" && pwd -P)
build_dir=$(cd "$build_dir" && pwd -P)
[[ -f $spdk_dir/mk/config.mk && -x $spdk_dir/build/bin/spdk_tgt ]] ||
	die "$spdk_dir_given is not a built SPDK tree (mk/config.mk, build/bin/spdk_tgt)"
cfg_debug=$(sed -n 's/^CONFIG_DEBUG?=//p' "$spdk_dir/mk/config.mk")
cfg_arch=$(sed -n 's/^CONFIG_ARCH?=//p' "$spdk_dir/mk/config.mk")
if [[ $variant == debug && $cfg_debug != y ]] || [[ $variant == release && $cfg_debug == y ]]; then
	die "--variant $variant does not match $spdk_dir_given (CONFIG_DEBUG=$cfg_debug)"
fi
IFS=, read -r -a kind_list <<< "$kinds"
((${#kind_list[@]})) || die "--kinds is empty"
for k in "${kind_list[@]}"; do
	case "$k" in dnv | spdk | stock) ;; *) die "unknown stage kind '$k' (dnv, spdk, stock)" ;; esac
done
if [[ -n $name ]]; then
	((${#kind_list[@]} == 1)) || die "--name names a single stage: give exactly one kind with --kinds"
	[[ $name =~ ^[A-Za-z0-9][A-Za-z0-9._-]*$ ]] || die "--name '$name': letters, digits and '._-' only"
fi
if [[ -z $dnv_tgt_expect ]]; then
	if [[ -n $dnv_tgt ]]; then dnv_tgt_expect=auto; else dnv_tgt_expect=fork; fi
fi
case "$dnv_tgt_expect" in fork | stock | auto) ;; *) die "--dnv-tgt-expect must be fork, stock or auto" ;; esac
[[ -n $dnv_tgt ]] || dnv_tgt=$build_dir/bin/dnv_tgt
[[ -f $LIST ]] || die "missing $LIST"
[[ -f $NM_AUDIT ]] || die "missing $NM_AUDIT (the nm audit): it is needed to label every staged binary"
for t in nm ldd sha256sum rsync cmp; do
	command -v "$t" > /dev/null || die "$t is missing on this build host (scripts/install-deps.sh)"
done

# Paths of this build host that must not appear in a stage's text files.
leak_patterns=("$DNV_ROOT" "$spdk_dir" "$build_dir")
for p in "$spdk_dir_given" "$build_dir_given"; do
	[[ $p == /* ]] && leak_patterns+=("$p")
done
# the home directory, when it is a normal one (a directory below /home). SPDK's own text may hold
# such a path by chance (scripts/vagrant/ names the home of its Vagrant box's user): see upstream_text.
home_pattern=
if [[ -n ${HOME:-} && ${HOME%/*} == /home ]]; then home_pattern=${HOME%/}/; fi

# --- the list ---------------------------------------------------------------------------------------
# entries: "KINDS<TAB>SOURCE<TAB>PATH<TAB>DEST<TAB>OPTIONAL<TAB>AUDIT", OPTIONAL and AUDIT "-" when
# not given (a tab is whitespace to read: an empty field between two tabs would vanish)
entries=()
lineno=0
while IFS= read -r line || [[ -n $line ]]; do
	lineno=$((lineno + 1))
	line=${line%%#*}
	read -r -a f <<< "$line"
	((${#f[@]})) || continue
	((${#f[@]} >= 3 && ${#f[@]} <= 6)) || die "$LIST:$lineno: want KINDS SOURCE PATH [DEST] [optional] [audit=fork|stock]"
	dest=${f[3]:--}
	[[ $dest == - ]] && dest=${f[2]}
	opt= audit=
	for x in "${f[@]:4}"; do
		case "$x" in
		optional) [[ -z $opt ]] || die "$LIST:$lineno: 'optional' twice"; opt=optional ;;
		audit=fork | audit=stock) [[ -z $audit ]] || die "$LIST:$lineno: audit= twice"; audit=${x#audit=} ;;
		*) die "$LIST:$lineno: unknown flag '$x'" ;;
		esac
	done
	if [[ -n $audit ]]; then
		# a per-file expectation of the nm audit: one file copied to one file of the stage
		case "${f[1]}" in
		spdk | fork | build | repo) ;;
		*) die "$LIST:$lineno: audit= goes with a copied file (source spdk, fork, build or repo)" ;;
		esac
		[[ ${f[2]} != */ && ${f[2]} != *[*?[]* && $dest != */ ]] ||
			die "$LIST:$lineno: audit= names one file: PATH and DEST must be files, not a directory or a glob"
	fi
	entries+=("${f[0]}"$'\t'"${f[1]}"$'\t'"${f[2]}"$'\t'"$dest"$'\t'"${opt:--}"$'\t'"${audit:--}")
done < "$LIST"

# --- helpers ----------------------------------------------------------------------------------------
STAGE= # the stage being assembled
cleanup() {
	local rc=$?
	[[ -n $STAGE && -d $STAGE ]] && rm -rf "$STAGE"
	((rc == 0)) || printf '%s: failed (exit %s); no stage was replaced\n' "$DNV_PROG" "$rc" >&2
	return 0
}
trap cleanup EXIT

kind_matches() { # kind_matches KINDS KIND
	[[ $1 == all ]] && return 0
	local k
	local -a ks
	IFS=, read -r -a ks <<< "$1"
	for k in "${ks[@]}"; do [[ $k == "$2" ]] && return 0; done
	return 1
}

RSYNC_EXCLUDES=(--exclude=__pycache__ --exclude='*.pyc' --exclude='*.o' --exclude='*.d' --exclude='*.a'
	--exclude='*.gcno' --exclude='*.gcda')

# no_elf_from_spdk_test ROOT FILE...: SPDK_DIR/test/ holds stock ELF programs (bdev_svc, esnap)
no_elf_from_spdk_test() {
	local root=$1 f
	shift
	for f in "$@"; do
		if dnv_is_elf "$f"; then die "refusing to stage the ELF file SPDK_DIR/${f#"$root"/}: no ELF file is taken from SPDK_DIR/test/ (stock code under a fork label)"; fi
	done
}

# copy_entry SRC_ROOT SRC_LABEL PATH DEST OPTIONAL
copy_entry() {
	local root=$1 label=$2 path=$3 dest=$4 opt=$5 spdk_test=0 f
	[[ $label == spdk && $path == test/* ]] && spdk_test=1
	if [[ $path == */ ]]; then
		if [[ ! -d $root/$path ]]; then
			[[ $opt == optional ]] && { say "note: $label/$path does not exist: skipped"; return 0; }
			die "missing directory $label/$path"
		fi
		[[ $dest == */ ]] || die "a directory goes to a directory: '$dest' must end in /"
		if ((spdk_test)); then
			# the files rsync below copies (the same exclusions)
			local -a list
			mapfile -d '' list < <(find "$root/$path" -name __pycache__ -prune -o -type f ! -name '*.pyc' \
				! -name '*.o' ! -name '*.d' ! -name '*.a' ! -name '*.gcno' ! -name '*.gcda' -print0)
			no_elf_from_spdk_test "$root" "${list[@]}"
		fi
		mkdir -p "$STAGE/$dest"
		rsync -a "${RSYNC_EXCLUDES[@]}" "$root/$path" "$STAGE/$dest"
	elif [[ $path == *[*?[]* ]]; then
		[[ $dest == */ ]] || die "a glob goes to a directory: '$dest' must end in /"
		local -a files=()
		shopt -s nullglob
		# shellcheck disable=SC2206 # the glob is meant to expand
		files=($root/$path)
		shopt -u nullglob
		if ((${#files[@]} == 0)); then
			[[ $opt == optional ]] && { say "note: $label/$path matches nothing: skipped"; return 0; }
			die "$label/$path matches nothing"
		fi
		((spdk_test)) && no_elf_from_spdk_test "$root" "${files[@]}"
		mkdir -p "$STAGE/$dest"
		for f in "${files[@]}"; do
			[[ -f $f ]] && cp -p "$f" "$STAGE/$dest"
		done
	else
		if [[ ! -f $root/$path ]]; then
			[[ $opt == optional ]] && { say "note: $label/$path does not exist: skipped"; return 0; }
			die "missing file $label/$path"
		fi
		((spdk_test)) && no_elf_from_spdk_test "$root" "$root/$path"
		[[ $dest != */ ]] || dest=$dest$(basename "$path")
		mkdir -p "$(dirname "$STAGE/$dest")"
		cp -p "$root/$path" "$STAGE/$dest"
	fi
}

MARKER_LINE='[ -e /etc/dnv-test-vm ] || { echo "refusing to run: /etc/dnv-test-vm is missing, so this machine is not a dnv test VM (SPDK runs only on a test VM; scripts/vm-setup.sh writes the marker)" >&2; exit 1; } # dnv: added to this staged copy by scripts/stage.sh'

# add_marker FILE: put the marker check into a staged copy. It replaces the first comment line that
# is a bare "#" among the first 20 lines (so that line numbers in traces stay those of the
# original); without one it goes right after the "#!" line.
add_marker() {
	local f=$1 tmp=$1.marker.$$ n
	[[ -f $f ]] || die "marker: $f is not in the stage"
	n=$(head -n 20 "$f" | grep -n -m1 -x '#' | cut -d: -f1 || true)
	if [[ -n $n ]]; then
		awk -v n="$n" -v l="$MARKER_LINE" 'NR == n { print l; next } { print }' "$f" > "$tmp"
	elif head -n 1 "$f" | grep -q '^#!'; then
		awk -v l="$MARKER_LINE" 'NR == 1 { print; print l; next } { print }' "$f" > "$tmp"
	else
		{ printf '%s\n' "$MARKER_LINE"; cat "$f"; } > "$tmp"
	fi
	chmod --reference="$f" "$tmp"
	touch --reference="$f" "$tmp"
	mv "$tmp" "$f"
	grep -qxF "$MARKER_LINE" "$f" || die "marker: could not add the check to $f"
}

# strip_config FILE: drop the build host's SPDK_DIR prefix from a generated configuration file
strip_config() {
	local f=$1
	[[ -f $f ]] || die "config: $f is not in the stage"
	python3 -B - "$f" "$spdk_dir" "$spdk_dir_given" << 'EOF'
import sys
path, prefixes = sys.argv[1], sorted(set(sys.argv[2:]), key=len, reverse=True)
with open(path, encoding='utf-8', errors='surrogateescape') as fh:
    text = fh.read()
for p in prefixes:
    if p.startswith('/'):
        text = text.replace(p.rstrip('/') + '/', '').replace(p.rstrip('/'), '.')
with open(path, 'w', encoding='utf-8', errors='surrogateescape') as fh:
    fh.write(text)
EOF
}

# stage_elfs: every ELF file of the stage, relative paths, NUL-separated
stage_elfs() {
	local f
	while IFS= read -r -d '' f; do
		dnv_is_elf "$STAGE/$f" && printf '%s\0' "$f"
	done < <(cd "$STAGE" && find . -type f -printf '%P\0' | LC_ALL=C sort -z)
}

# copy_sanitizer_libs DEST: the sanitizer runtimes the staged binaries resolve on this build host
copy_sanitizer_libs() {
	local dest=$1 f soname path
	local -A libs=()
	while IFS= read -r -d '' f; do
		[[ $f == "$dest"* ]] && continue
		while read -r soname path; do
			libs[$soname]=$path
		done < <(ldd "$STAGE/$f" 2> /dev/null |
			awk '$2 == "=>" && $3 ~ /^\// && $1 ~ /^lib(asan|ubsan|lsan|tsan|hwasan)\.so/ { print $1, $3 }')
	done < <(stage_elfs)
	((${#libs[@]})) || { say "no sanitizer runtime needed (variant $variant)"; return 0; }
	[[ $variant == debug ]] || die "release stage, but the binaries need sanitizer runtimes (${!libs[*]}): is --spdk-dir a release tree?"
	mkdir -p "$STAGE/$dest"
	for soname in "${!libs[@]}"; do
		cp -L "${libs[$soname]}" "$STAGE/$dest$soname"
		chmod 0644 "$STAGE/$dest$soname"
		say "sanitizer runtime $dest$soname <- ${libs[$soname]}"
	done
	SANITIZER_LIBS=$(printf '%s\n' "${!libs[@]}" | LC_ALL=C sort | paste -sd, -)
}

# classify FILE: fork, stock or none (the rule of scripts/nm-audit.sh, for the manifest)
classify() {
	local syms init ab
	syms=$(nm "$1" 2> /dev/null) || { echo none; return; }
	init=$(grep -c ' [Tt] spdk_bs_init$' <<< "$syms" || true)
	ab=$(grep -c ' [Tt] spdk_bs_set_abandoned$' <<< "$syms" || true)
	if ((init == 0)); then
		echo none
	elif ((ab > 0)); then
		echo fork
	else
		echo stock
	fi
}

# The stage's DNV_SOURCE line: this folder's git tree id (tree=unknown outside git), the variant,
# the kind, the dnv_tgt's label, the F-suite's source (fork: blobstore/spdk/ of this folder, for
# every kind), SPDK_DIR's version and commit, the CPU baseline, with ROOT 1 (the stage holds files
# of the repository around this folder, beside the Go agents that make built from it) the
# repository's tree id, " dirty" for uncommitted changes (in this folder; with ROOT 1 anywhere in
# the repository).
source_line() { # source_line KIND DNV_TGT_LABEL FSUITE ROOT
	local tree=unknown dirty= spdk_ver spdk_commit= repo= where=$DNV_ROOT
	if git -C "$DNV_ROOT" rev-parse --is-inside-work-tree > /dev/null 2>&1; then
		tree=$(git -C "$DNV_ROOT" rev-parse --verify -q 'HEAD:./' 2> /dev/null || echo unknown)
		if (($4)); then
			repo=" repo=$(git -C "$REPO_ROOT" rev-parse --verify -q 'HEAD^{tree}' 2> /dev/null || echo unknown)"
			where=$REPO_ROOT
		fi
		if [[ -n $(git --no-optional-locks -C "$where" status --porcelain -- . 2> /dev/null | head -n 1) ]]; then
			dirty=" dirty"
		fi
	elif (($4)); then
		repo=" repo=unknown"
	fi
	spdk_ver=$(awk '$1 == "#define" && $2 == "SPDK_VERSION_MAJOR" { ma = $3 } $1 == "#define" && $2 == "SPDK_VERSION_MINOR" { mi = $3 }
		END { if (ma != "") printf "v%s.%02d", ma, mi; else printf "unknown" }' "$spdk_dir/include/spdk/version.h" 2> /dev/null || echo unknown)
	if [[ $(git -C "$spdk_dir" rev-parse --show-toplevel 2> /dev/null) == "$spdk_dir" ]]; then
		spdk_commit=@$(git -C "$spdk_dir" rev-parse --short=12 HEAD 2> /dev/null || echo unknown)
	fi
	printf 'dataplane tree=%s variant=%s kind=%s dnv_tgt=%s fsuite=%s spdk=%s%s arch=%s%s%s\n' \
		"$tree" "$variant" "$1" "$2" "$3" "$spdk_ver" "$spdk_commit" "${cfg_arch:-?}" "$repo" "$dirty"
}

# upstream_text REL: true when the staged text file REL is SPDK's own: byte-identical to SPDK_DIR/REL,
# which SPDK's git tracks and has unmodified (so no build or configure run of this host wrote it).
# Only the home-directory pattern spares such a file; the paths of the trees used are never spared.
upstream_text() {
	local rel=$1
	[[ -f $spdk_dir/$rel ]] && cmp -s "$STAGE/$rel" "$spdk_dir/$rel" || return 1
	git --no-optional-locks -C "$spdk_dir" ls-files --error-unmatch -- "$rel" > /dev/null 2>&1 || return 1
	git --no-optional-locks -C "$spdk_dir" diff --quiet HEAD -- "$rel" > /dev/null 2>&1
}

# --- one stage --------------------------------------------------------------------------------------
assemble() {
	local kind=$1 out stage_name e kinds_f src path dest opt audit fsuite=fork dnvtgt_label=none root_files=0
	local -A expect=()
	SANITIZER_LIBS=none
	if [[ -n $name ]]; then
		out=$build_dir/$name
		stage_name=${name#stage-}
	else
		out=$build_dir/stage-$kind
		stage_name=$kind
	fi
	[[ $stage_name == *-"$variant" ]] || stage_name=$stage_name-$variant
	say "assembling the $kind stage $stage_name in ${out#"$DNV_ROOT"/}"
	STAGE=$out.tmp.$$
	rm -rf "$STAGE"
	mkdir -p "$STAGE"

	if [[ $kind == dnv ]]; then
		[[ -f $dnv_tgt ]] || die "missing $dnv_tgt (the dnv_tgt of the dnv stage; run make first)"
		if [[ $dnv_tgt_expect == auto ]]; then
			dnv_tgt_expect=$(classify "$dnv_tgt")
			[[ $dnv_tgt_expect != none ]] || die "$dnv_tgt holds no lvol stack (spdk_bs_init): not a dnv_tgt"
			say "dnv_tgt $dnv_tgt: nm finds the $dnv_tgt_expect lvol stack; the stage is labelled so"
		fi
		dnvtgt_label=$dnv_tgt_expect
		expect[build/bin/dnv_tgt]=$dnv_tgt_expect
		expect[build/bin/spdk_tgt]=$dnv_tgt_expect
	fi

	for e in "${entries[@]}"; do
		IFS=$'\t' read -r kinds_f src path dest opt audit <<< "$e"
		[[ $opt == - ]] && opt=
		[[ $audit == - ]] && audit=
		kind_matches "$kinds_f" "$kind" || continue
		# the entry's own expectation of the nm audit for the file it stages (audit=)
		[[ -z $audit ]] || expect[$dest]=$audit
		case "$src" in
		spdk) copy_entry "$spdk_dir" spdk "$path" "$dest" "$opt" ;;
		fork) copy_entry "$FORK" fork "$path" "$dest" "$opt" ;;
		repo) copy_entry "$DNV_ROOT" repo "$path" "$dest" "$opt" ;;
		root)
			# rule 6's exception: one file of the repository around this folder (make check:
			# scripts/check_portable.conf lists the files the list may name)
			[[ -f $REPO_ROOT/go.mod ]] ||
				die "$LIST: the source root reads dnv's repository around this folder, but its parent has no go.mod (a copy of the folder alone cannot make a $kind stage)"
			[[ $path != */ && $path != *[*?[]* && $path != /* && $path != *..* ]] ||
				die "$LIST: a root entry names one file of the repository by its path there (got '$path')"
			copy_entry "$REPO_ROOT" root "$path" "$dest" "$opt"
			root_files=1
			;;
		build)
			if [[ $kind == dnv && $dnv_tgt_expect == stock && ($path == mutants/ || $path == product/*) ]]; then
				say "note: $path left out: a stage whose dnv_tgt has the stock lvol stack carries no mutants and no product"
				continue
			fi
			copy_entry "$build_dir" build "$path" "$dest" "$opt"
			;;
		dnvtgt)
			mkdir -p "$(dirname "$STAGE/$dest")"
			cp -p "$dnv_tgt" "$STAGE/$dest"
			;;
		link)
			[[ -f $STAGE/$path ]] || die "link: $path is not in the stage"
			mkdir -p "$(dirname "$STAGE/$dest")"
			ln -f "$STAGE/$path" "$STAGE/$dest"
			;;
		marker) add_marker "$STAGE/$path" ;;
		config) strip_config "$STAGE/$path" ;;
		sanitizer-libs) copy_sanitizer_libs "$path" ;;
		*) die "$LIST: unknown source '$src'" ;;
		esac
	done
	[[ -x $STAGE/build/bin/spdk_tgt ]] || die "the $kind stage has no build/bin/spdk_tgt: check $LIST"

	# no path of the build host in any text file (ELF files are binary and skipped by -I)
	local -a gargs=()
	for p in "${leak_patterns[@]}"; do gargs+=(-e "$p"); done
	local leaks
	leaks=$(cd "$STAGE" && grep -rIn -F "${gargs[@]}" . 2> /dev/null | head -n 20 || true)
	if [[ -n $home_pattern ]]; then
		local hf
		while IFS= read -r -d '' hf; do
			hf=${hf#./}
			upstream_text "$hf" && continue
			leaks+=${leaks:+$'\n'}$(cd "$STAGE" && grep -H -n -m 5 -F -e "$home_pattern" -- "./$hf")
		done < <(cd "$STAGE" && grep -rIlZ -F -e "$home_pattern" . 2> /dev/null || true)
	fi
	if [[ -n $leaks ]]; then
		printf '%s\n' "$leaks" >&2
		die "the $kind stage holds paths of this build host (above); a stage must hold none"
	fi

	# the source line and the stage's description (written before the audit and the manifest)
	source_line "$kind" "$dnvtgt_label" "$fsuite" "$root_files" > "$STAGE/DNV_SOURCE"
	local mutants=0
	[[ -d $STAGE/dnv/build/mutants ]] && mutants=$(find "$STAGE/dnv/build/mutants" -maxdepth 1 -type f -name 'dnv_tgt_*' | wc -l)
	mkdir -p "$STAGE/dnv"
	{
		echo "# written by scripts/stage.sh; KEY=VALUE, read by scripts/vm-run.sh and dnv/scripts/vm/*.sh"
		echo "DNV_STAGE_NAME=$stage_name"
		echo "DNV_STAGE_KIND=$kind"
		echo "DNV_STAGE_VARIANT=$variant"
		echo "DNV_STAGE_ARCH=${cfg_arch:-unknown}"
		echo "DNV_STAGE_DNV_TGT=$dnvtgt_label"
		echo "DNV_STAGE_MUTANTS=$mutants"
		echo "DNV_STAGE_SANITIZER_LIBS=$SANITIZER_LIBS"
		echo "DNV_STAGE_FSUITE=$fsuite"
	} > "$STAGE/dnv/stage.env"

	# nm audit of every ELF file, with the expectation of the stage kind (or of its entry: audit=)
	local -a elfs=() fork_files=() stock_files=()
	local default_expect=fork x
	[[ $kind == stock ]] && default_expect=stock
	mapfile -d '' elfs < <(stage_elfs)
	for f in "${elfs[@]}"; do
		x=${expect[$f]:-$default_expect}
		if [[ $x == fork ]]; then fork_files+=("$f"); else stock_files+=("$f"); fi
	done
	: > "$STAGE/dnv/nm-audit.txt"
	if ((${#fork_files[@]})); then
		(cd "$STAGE" && bash "$NM_AUDIT" fork "${fork_files[@]}") >> "$STAGE/dnv/nm-audit.txt" 2>&1 || {
			cat "$STAGE/dnv/nm-audit.txt" >&2
			die "nm audit (fork) failed in the $kind stage"
		}
	fi
	if ((${#stock_files[@]})); then
		(cd "$STAGE" && bash "$NM_AUDIT" stock "${stock_files[@]}") >> "$STAGE/dnv/nm-audit.txt" 2>&1 || {
			cat "$STAGE/dnv/nm-audit.txt" >&2
			die "nm audit (stock) failed in the $kind stage"
		}
	fi

	# the manifest: path, size, SHA-256, fork|stock|none for ELF files (- for other files)
	local -A class=()
	for f in "${elfs[@]}"; do class[$f]=$(classify "$STAGE/$f"); done
	{
		printf '# path\tsize\tsha256\tclass  (class: fork|stock|none for ELF files by the rule of scripts/nm-audit.sh, - otherwise;\n'
		printf '# ELF files carry the build host'"'"'s compile paths in their debug information)\n'
		local sum fpath size
		while IFS= read -r line; do
			sum=${line%% *}
			fpath=${line#*  }
			size=$(stat -c %s "$STAGE/$fpath")
			printf '%s\t%s\t%s\t%s\n' "$fpath" "$size" "$sum" "${class[$fpath]:--}"
		done < <(cd "$STAGE" && find . -type f ! -path ./dnv/MANIFEST.tsv -printf '%P\0' | LC_ALL=C sort -z |
			xargs -0 sha256sum)
	} > "$STAGE/dnv/MANIFEST.tsv"

	# in place
	if [[ -e $out ]]; then
		[[ -f $out/dnv/stage.env || -f $out/DNV_SOURCE || -z $(ls -A "$out") ]] ||
			die "$out exists and is not a stage; not replacing it"
		rm -rf "$out"
	fi
	mv "$STAGE" "$out"
	STAGE=
	local nfiles nelf size_h
	nfiles=$(($(wc -l < "$out/dnv/MANIFEST.tsv") - 2))
	nelf=${#elfs[@]}
	size_h=$(du -sh "$out" | cut -f1)
	say "stage $stage_name ready: ${out#"$DNV_ROOT"/} ($nfiles files, $nelf ELF, $size_h)"
	for f in "${elfs[@]}"; do printf '    %-6s %s\n' "${class[$f]}" "$f"; done
	say "source: $(cat "$out/DNV_SOURCE")"
}

for k in "${kind_list[@]}"; do
	assemble "$k"
done
