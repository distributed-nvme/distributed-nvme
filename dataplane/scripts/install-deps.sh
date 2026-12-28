#!/usr/bin/env bash
# SPDX-License-Identifier: MIT
# Copyright (c) 2026 dnv authors
#
# Build-host dependencies of dataplane (Ubuntu 24.04 or 26.04, x86-64).
#
#   scripts/install-deps.sh          print the apt command
#   scripts/install-deps.sh --yes    run it (as root, or through sudo)
#
# The list is explicit on purpose. Do not use SPDK's scripts/pkgdep.sh instead: it builds a Python
# environment from the network and writes into the SPDK tree. Do not install libbsd-dev or
# libarchive-dev: SPDK's configure picks them up when present, and the binaries then need those
# libraries on the test VM too.
#
# The build host never runs SPDK programs, so it needs no hugepages and no root beyond this step.
set -euo pipefail

PKGS=(
	# compilers and build tools
	gcc g++ make pkg-config binutils git ca-certificates file rsync patch
	# SPDK's and DPDK's build helpers
	python3 python3-yaml python3-jinja2 python3-tabulate python3-pyelftools meson ninja-build
	nasm autoconf automake libtool help2man
	# libraries SPDK links against
	libaio-dev libssl-dev uuid-dev libnuma-dev libcunit1-dev libncurses-dev libkeyutils-dev
	# the lab's message classes of pb/schema.proto (make pb: apt's protoc and the well-known
	# types' .proto files it imports) and the lab's gRPC calls to the Go agents
	protobuf-compiler libprotobuf-dev python3-protobuf python3-grpcio
	# the Go agents (make agents, and make stage through it): Go, the version the repository's
	# go.mod names or newer; an older go fetches that toolchain itself (network), unless
	# GOTOOLCHAIN=local forbids it
	golang-go
	# reaching the test VM
	openssh-client
)

cmd=(apt-get install -y --no-install-recommends "${PKGS[@]}")

if [ "${1:-}" != "--yes" ]; then
	echo "Packages needed on the build host:"
	echo "  sudo apt-get update && sudo ${cmd[*]}"
	echo "Run 'scripts/install-deps.sh --yes' to install them."
	exit 0
fi

if [ "$(id -u)" -eq 0 ]; then
	sudo=()
elif command -v sudo > /dev/null; then
	sudo=(sudo)
else
	echo "install-deps.sh: need root or sudo to install packages" >&2
	exit 1
fi
export DEBIAN_FRONTEND=noninteractive
"${sudo[@]}" env DEBIAN_FRONTEND=noninteractive apt-get update
"${sudo[@]}" env DEBIAN_FRONTEND=noninteractive "${cmd[@]}"
echo "install-deps.sh: done"
