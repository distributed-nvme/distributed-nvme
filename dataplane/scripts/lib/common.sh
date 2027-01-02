# SPDX-License-Identifier: MIT
# Copyright (c) 2026 dnv authors
#
# Shared helpers of the build-host scripts (stage.sh, vm-setup.sh, vm-run.sh, regression.sh,
# fork-diff.sh). Sourced, not run.
#
# Sets DNV_ROOT, the dataplane folder, from this file's own location: no script knows a user
# name, a home directory or the folder's place on the disk.
#
# dnv_load_env reads local.env (ignored by git; local.env.example documents it). A variable that is
# already set in the environment wins over the file.

DNV_ROOT=$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd -P)
DNV_PROG=${DNV_PROG:-$(basename "$0")}

say() { printf '%s: %s\n' "$DNV_PROG" "$*"; }
warn() { printf '%s: WARNING: %s\n' "$DNV_PROG" "$*" >&2; }
die() {
	printf '%s: ERROR: %s\n' "$DNV_PROG" "$*" >&2
	exit 1
}

# q ARG...: the arguments quoted for a (bash) remote shell, joined by blanks
q() {
	local out
	printf -v out '%q ' "$@"
	printf '%s' "${out% }"
}

DNV_ENV_KEYS=(DNV_TEST_VM DNV_TEST_VM_MIRROR DNV_VM_DIR DNV_RESULTS_DIR DNV_SSH_OPTS DNV_LOCK_WAIT JOBS)

dnv_load_env() {
	local f=$DNV_ROOT/local.env k
	local -A pre=()
	for k in "${DNV_ENV_KEYS[@]}"; do
		if [[ -n ${!k+x} ]]; then pre[$k]=${!k}; fi
	done
	if [[ -f $f ]]; then
		# A carriage return (CRLF line ends, e.g. from a Windows editor) would end up in the values
		! grep -q $'\r' "$f" ||
			die "$f holds a carriage return (CRLF line ends): convert it to LF, e.g. sed -i 's/\\r\$//' $f"
		# shellcheck disable=SC1090
		. "$f" || die "cannot read $f (bash NAME=value lines; see local.env.example)"
	fi
	for k in DNV_TEST_VM DNV_TEST_VM_MIRROR; do
		[[ ${!k:-} != *[\<\>]* ]] || die "$k='${!k}' still holds a placeholder: put the real <user>@<host> into $f"
	done
	for k in "${!pre[@]}"; do printf -v "$k" '%s' "${pre[$k]}"; done
	DNV_VM_DIR=${DNV_VM_DIR:-/var/tmp/dnv-spdk-prototype}
	DNV_VM_DIR=${DNV_VM_DIR%/}
	DNV_RESULTS_DIR=${DNV_RESULTS_DIR:-$DNV_ROOT/results}
	DNV_LOCK_WAIT=${DNV_LOCK_WAIT:-600}
	dnv_check_vm_dir "$DNV_VM_DIR"
	DNV_SSH=(-o BatchMode=yes -o ConnectTimeout=15 -o ServerAliveInterval=30 -o ServerAliveCountMax=10)
	if [[ -n ${DNV_SSH_OPTS:-} ]]; then
		local -a extra
		read -r -a extra <<< "$DNV_SSH_OPTS"
		DNV_SSH+=("${extra[@]}")
	fi
}

# dnv_check_vm_dir DIR: DNV_VM_DIR must be a plain absolute directory of its own, outside any home
# directory (so that logs and results carry no login name). The clean step kills every process whose
# executable lies below it, so a short or system path is refused.
dnv_check_vm_dir() {
	local d=$1
	[[ $d =~ ^/[A-Za-z0-9._/-]+$ ]] || die "DNV_VM_DIR='$d' must be an absolute path of letters, digits, '._-/'"
	[[ $d != *//* && $d != */./* && $d != */../* && $d != */. && $d != */.. ]] || die "DNV_VM_DIR='$d' is not a normalized path"
	local top=${d#/}
	top=/${top%%/*}
	[[ $top != /home && $top != /root ]] || die "DNV_VM_DIR='$d' lies in a home directory; use a directory such as /var/tmp/dnv-spdk-prototype"
	case "$d" in
	/ | /bin | /boot | /dev | /etc | /lib | /lib64 | /opt | /proc | /run | /sbin | /srv | /sys | /tmp | /usr | /var | /var/lib | /var/tmp | /usr/* | /etc/* | /proc/* | /sys/* | /dev/* | /boot/*)
		die "DNV_VM_DIR='$d' is a system directory; use a directory of its own such as /var/tmp/dnv-spdk-prototype"
		;;
	esac
}

# dnv_vm_addr ROLE: the ssh destination for the blobstore or the mirror suites
dnv_vm_addr() {
	case "$1" in
	blobstore)
		[[ -n ${DNV_TEST_VM:-} ]] || die "DNV_TEST_VM is not set: put the test VM (user@host) into $DNV_ROOT/local.env (see local.env.example)"
		printf '%s\n' "$DNV_TEST_VM"
		;;
	mirror)
		if [[ -n ${DNV_TEST_VM_MIRROR:-} ]]; then
			printf '%s\n' "$DNV_TEST_VM_MIRROR"
		else
			[[ -n ${DNV_TEST_VM:-} ]] || die "DNV_TEST_VM is not set: put the test VM (user@host) into $DNV_ROOT/local.env (see local.env.example)"
			printf '%s\n' "$DNV_TEST_VM"
		fi
		;;
	*) die "unknown VM role '$1' (blobstore or mirror)" ;;
	esac
}

# dnv_vm_key ADDR: a short name for a VM that does not show its address (lock file names)
dnv_vm_key() { printf '%s' "$1" | sha256sum | cut -c1-12; }

# dnv_show CMD...: print a command the way it would run (dry run and logs)
dnv_show() { printf '+ %s\n' "$(q "$@")"; }

# vm_ssh ADDR REMOTE_COMMAND: run a command string on the VM (no stdin); honours DNV_DRY_RUN=1
vm_ssh() {
	local addr=$1
	shift
	if [[ ${DNV_DRY_RUN:-0} == 1 ]]; then
		printf '+ ssh %s %s\n' "$addr" "$*"
		return 0
	fi
	ssh -n "${DNV_SSH[@]}" "$addr" "$*"
}

# vm_script ADDR FILE [ARG...]: run a local bash script on the VM as root. The script travels in
# the command line (base64), so it needs nothing on the VM and leaves nothing behind.
vm_script() {
	local addr=$1 file=$2 b64
	shift 2
	[[ -f $file ]] || die "missing $file"
	if [[ ${DNV_DRY_RUN:-0} == 1 ]]; then
		printf '+ ssh %s sudo bash <%s> %s\n' "$(q "$addr")" "${file#"$DNV_ROOT"/}" "$(q "$@")"
		return 0
	fi
	b64=$(base64 -w0 < "$file")
	ssh -n "${DNV_SSH[@]}" "$addr" "sudo bash -c \"\$(printf %s $b64 | base64 -d)\" $(q "$(basename "$file")" "$@")"
}

# dnv_rsync ARG...: rsync over the same ssh options; the remote side runs as root (tests leave
# root-owned files in a deployed stage, so a plain rsync --delete would fail on the second deploy)
dnv_rsync() {
	# rsync splits -e on blanks and does not understand backslash quoting: the ssh options are
	# plain words (DNV_SSH_OPTS must not contain blanks inside one option)
	local -a cmd=(rsync -e "ssh ${DNV_SSH[*]}" --rsync-path="sudo rsync" "$@")
	if [[ ${DNV_DRY_RUN:-0} == 1 ]]; then
		dnv_show "${cmd[@]}"
		return 0
	fi
	"${cmd[@]}"
}

# dnv_is_elf FILE: true if FILE starts with the ELF magic
dnv_is_elf() {
	local m=
	[[ -f $1 && ! -L $1 ]] || return 1
	IFS= read -r -d '' -n 4 m < "$1" 2> /dev/null || true
	[[ $m == $'\x7fELF' ]]
}

# dnv_stage_get STAGE KEY: a value of STAGE/dnv/stage.env (KEY=VALUE lines)
dnv_stage_get() {
	local f=$1/dnv/stage.env
	[[ -f $f ]] || return 1
	sed -n "s/^$2=//p" "$f" | head -n 1
}
