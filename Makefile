# dnv build entry points (layout.md, Protobuf generation; layout.md,
# `cmd/` wiring; the release archive, layout.md, Directory tree; the data
# plane's build of dnv_tgt, dataplane.md DP9).
GO ?= go
PROTOC ?= protoc

# The cmd/ directories that already contain Go sources.
CMDS := $(sort $(patsubst cmd/%/,%,$(dir $(wildcard cmd/*/*.go))))

.PHONY: all gen fmt build vet test test-race fetch-etcd release clean \
	dataplane dataplane-release dataplane-product dataplane-unit dataplane-check dataplane-stage

all: build

# Regenerate pb/schema.pb.go and pb/schema_grpc.pb.go. Only needed when
# pb/schema.proto changes; the generated files are committed, so plain
# build/test never require protoc.
# Requires protoc, protoc-gen-go and protoc-gen-go-grpc on PATH.
gen:
	$(PROTOC) \
		--go_out=. --go_opt=paths=source_relative \
		--go-grpc_out=. --go-grpc_opt=paths=source_relative \
		pb/schema.proto

# Format sources: gofmt for Go, clang-format for the proto (settings in
# .clang-format; the binary comes from `pip install clang-format`).
CLANG_FORMAT ?= clang-format

fmt:
	gofmt -w .
	$(CLANG_FORMAT) -i pb/schema.proto

build:
	@for c in $(CMDS); do \
		echo "  build bin/$$c"; \
		$(GO) build -o bin/$$c ./cmd/$$c || exit 1; \
	done

vet:
	$(GO) vet ./...

# test runs every package's tests. The tests of etcdutil, model, gateway,
# worker, cdc and integtest/plant run against a real etcd (dnv-worker.md
# EU7). An ETCD_BIN that is not empty is passed on unchecked, a relative path
# taken from this directory, since each test binary runs in its own package's
# directory; the test binaries refuse one that names no file. With ETCD_BIN
# empty or unset the target takes etcd on the PATH, else the one `make
# fetch-etcd` leaves in integtest/bin/cache, and with neither it fails before
# go test runs. test-race picks the etcd binary the same way.
#
# The packages with files of the build tag dnvtest (the build the fake
# dnv_tgt plays when a test names none, and the test hooks of
# dnv-agent-test and the builds of dnv_tgt it takes, dnagent.md and
# cnagent.md), and the packages with a file that imports the fake
# (integtest/tgtfake), whose tests take that build and judge it, run their
# tests a second time with the tag, since the plain run builds none of
# those files.
DNVTEST_PKGS = $(sort $(dir $(shell find . -name '*.go' \
	-not -path './dataplane/*' -not -path './integtest/bin/*' \
	-exec grep -l -e '^//go:build dnvtest' \
		-e '"github.com/distributed-nvme/distributed-nvme/integtest/tgtfake"' \
		{} +)))
ETCD_PICK = bin="$$ETCD_BIN"; \
	if [ -z "$$bin" ]; then \
		bin=$$(command -v etcd) || \
		bin=$$(bash integtest/fetch_etcd.sh path) || { \
			echo "make $@: no etcd binary: set ETCD_BIN, put etcd on" \
				"the PATH, or run 'make fetch-etcd' to fetch it into" \
				"integtest/bin/cache" >&2; \
			exit 1; \
		}; \
	fi; \
	case "$$bin" in /*) ;; *) bin="$(CURDIR)/$$bin" ;; esac; \
	echo "make $@: etcd binary $$bin"

test:
	@$(ETCD_PICK); \
	ETCD_BIN="$$bin" $(GO) test ./... && \
	ETCD_BIN="$$bin" $(GO) test -tags dnvtest $(DNVTEST_PKGS)

# test-race runs the short tests (go test -short skips the full-shape tests
# and the slowest timing tests) of every package under the race detector,
# which needs cgo and so a C compiler on the machine. The detector
# multiplies the memory of each test binary, so RACE_P packages run at once
# and RACE_PARALLEL tests at once within a package; a machine with less
# memory lowers them. A test that fails now and then under it has its line
# in integtest/flakes.txt (layout.md, Directory tree). The hosted CI does not
# run this target: its image has no C compiler, and the target's memory was
# measured only on a laptop under a 12 GiB cap. The detector slows the
# worker's package past go test's default of 10 minutes (about 12 minutes
# alone), so each package gets RACE_TIMEOUT.
RACE_P ?= 4
RACE_PARALLEL ?= 2
RACE_TIMEOUT ?= 30m

test-race:
	@$(ETCD_PICK); \
	ETCD_BIN="$$bin" $(GO) test -race -short -p $(RACE_P) -parallel $(RACE_PARALLEL) -timeout $(RACE_TIMEOUT) ./...

# fetch-etcd fetches the etcd release the integration suites pin into
# integtest/bin/cache, where test finds it (dnv-worker.md EU7), and checks
# its digest, through fetch_etcd (integtest/fetch_etcd.sh), the suites' own
# path.
fetch-etcd:
	bash integtest/fetch_etcd.sh

# The data plane's targets each run one goal of dataplane/'s own Makefile
# (dataplane/README.md), which builds dnv_tgt, its modules and their unit
# tests against the SPDK trees dataplane/scripts/bootstrap.sh makes:
#   dataplane          its default goal: both builds of dnv_tgt
#                      (dataplane.md DP9) and the unit tests
#   dataplane-product  the product build
#   dataplane-release  the product build of the release variant, the
#                      dnv_tgt that make release ships (DNV_TGT, below)
#   dataplane-unit     builds the unit tests and runs them
#   dataplane-check    builds the default goal and runs the data plane's
#                      static checks
#   dataplane-stage    builds what the data plane's runs on the lane take
#                      and stages it
# A knob on this make's command line, such as VARIANT=release or JOBS=4,
# reaches dataplane/'s make; dataplane-release sets VARIANT itself.
# MAKELEVEL=0 lets that make choose its parallelism as when it runs on its
# own: its JOBS, or the job slots of this make when this make runs with -j.
dataplane:
	MAKELEVEL=0 $(MAKE) -C dataplane

dataplane-release:
	MAKELEVEL=0 $(MAKE) -C dataplane VARIANT=release product

dataplane-product:
	MAKELEVEL=0 $(MAKE) -C dataplane product

dataplane-unit:
	MAKELEVEL=0 $(MAKE) -C dataplane unit-run

dataplane-check:
	MAKELEVEL=0 $(MAKE) -C dataplane check

dataplane-stage:
	MAKELEVEL=0 $(MAKE) -C dataplane stage

# release builds the six programs for Linux x64 into one archive, beside
# the product dnv_tgt that DNV_TGT names (below), with a checksum file
# under RELEASE_OUT, _out/ by default (layout.md, Directory tree). VERSION is the exact
# tag on HEAD; an untagged HEAD or a tree that is not clean is refused, unless
# VERSION is given on the command line, which overrides both refusals; an
# environment VERSION is ignored. The CSI driver's manifests in the
# archive's deploy/ name its image by the version, a leading v dropped, so
# that a release names its own image (csi.md, Deployment); the tree's
# manifests keep the tag the csi suite builds. The six programs are static (cgo off), free of
# build paths (-trimpath) and stripped (-s -w); Go stamps the module version
# from the tag, so `go version -m` on each binary still prints it. Go takes
# the version from the nearest directory, at or above the tree, whose .git
# is a directory: a checkout stamps its own commit, but a git worktree, whose
# .git is a file, would stamp the commit of the checkout whose folder holds
# it, or nothing, so the target refuses a tree whose .git is not a
# directory, whatever VERSION says. The archive is
# reproducible: a fixed owner, fixed modes (0644 for a file, 0755 for a
# directory or a program, whatever the builder's umask, as long as it leaves
# the owner read, write and execute, and with no setuid or setgid bit), sorted
# entries, the commit time of HEAD as every entry's time, and gzip without a
# timestamp, so a rebuild on the same commit with the same history and tags,
# the same Go and Go settings, tar and gzip, the same DNV_TGT file and no
# file git ignores under deploy/, gives the same checksum. Once a release is tagged, its schema's layout joins
# pb/testdata/<tag>/ (layout.md, Protobuf generation).
ifneq ($(origin VERSION),command line)
VERSION := $(shell git describe --tags --exact-match 2>/dev/null)
endif
RELEASE_DIR := dnv-$(VERSION)-linux-amd64
RELEASE_OUT ?= _out
# DNV_TGT is the dnv_tgt the release ships: the product build of the
# release variant (dataplane.md DP9), which make dataplane-release links
# from the SPDK tree that dataplane/scripts/bootstrap.sh --release-only
# makes, at the path DNV_TGT names by default; a relative DNV_TGT is taken
# from this directory. The release builds no dnv_tgt: one is linked once
# and every release build takes that same file, so that two builds of one
# commit give one checksum, as for the six programs. Before anything is
# built, scripts/check_release_tgt.sh refuses a DNV_TGT that is missing, no
# x86-64 ELF executable, the test build or no dnv_tgt, that carries a
# RUNPATH or an RPATH, or that needs a runtime library outside
# DNV_TGT_LIBS. It refuses as well a DNV_TGT whose version, which
# dataplane/Makefile links in from `git describe --tags --always --dirty`,
# is not this tree's, so that a dnv_tgt linked at another commit, or
# before the tag, never ships under this one, and one built from a tree
# with changes to tracked files, "-dirty", unless VERSION is given on the
# command line. The file goes into the archive as it is linked, as the
# program dnv_tgt with mode 0755: SPDK, DPDK and ISA-L linked in statically,
# its symbols and debug information kept, and with them the paths of the
# SPDK tree it was built against; it is no static program and takes its
# runtime libraries from the node. The archive carries, beside LICENSE,
# THIRD_PARTY_NOTICES, the license notices of the code linked into dnv_tgt:
# the tracked dataplane/THIRD_PARTY_NOTICES, copied as it is, since a release
# build has no SPDK tree to make it from; the data plane's make check holds
# it to the SPDK tree (dataplane.md DP9).
DNV_TGT ?= dataplane/build-rel/product/bin/dnv_tgt
# DNV_TGT_LIBS are the runtime libraries the release's dnv_tgt may need,
# each by its name before ".so", and so the ones a node that runs it
# installs: libaio; OpenSSL 3, libssl and libcrypto, whose libcrypto needs
# zlib (libz) and zstd (libzstd) in turn; libkeyutils; libnuma; libuuid; and
# the C library's own, libc, libm and the loader ld-linux-x86-64, with
# libpthread, libdl and librt, which an older C library keeps apart.
DNV_TGT_LIBS := libaio libssl libcrypto libz libzstd libkeyutils libnuma libuuid \
	libc libm ld-linux-x86-64 libpthread libdl librt
# IMAGE_TAG is the tag the release's CSI manifests give the driver's image:
# the release's version, with the v of a version such as v0.2.0 dropped,
# as docker tags are written; the release step refuses a tag docker would
# not take.
IMAGE_TAG := $(if $(filter v0% v1% v2% v3% v4% v5% v6% v7% v8% v9%,$(VERSION)),$(patsubst v%,%,$(VERSION)),$(VERSION))

release:
	@if [ ! -d "$(CURDIR)/.git" ]; then \
		echo "make release: $(CURDIR)/.git is not a directory (a git worktree, a submodule or a tree with no git), so the binaries would carry another checkout's commit or none; run make release in a clone" >&2; \
		exit 1; \
	fi
	@if [ -z "$(VERSION)" ]; then \
		echo "make release: HEAD carries no tag; tag it, or pass VERSION=<version>" >&2; \
		exit 1; \
	fi
	@if [ "$(origin VERSION)" != "command line" ] && [ -n "$$(git status --porcelain)" ]; then \
		echo "make release: the tree is not clean; commit or stash, or pass VERSION=<version>" >&2; \
		exit 1; \
	fi
	@bash scripts/check_release_tgt.sh $(if $(filter command line,$(origin VERSION)),--dirty-ok) \
		'$(DNV_TGT)' $(DNV_TGT_LIBS)
	rm -rf $(RELEASE_OUT)/$(RELEASE_DIR) $(RELEASE_OUT)/$(RELEASE_DIR).tar.gz $(RELEASE_OUT)/SHA256SUMS
	mkdir -p $(RELEASE_OUT)/$(RELEASE_DIR)
	@for c in $(CMDS); do \
		echo "  build $(RELEASE_OUT)/$(RELEASE_DIR)/$$c"; \
		CGO_ENABLED=0 GOOS=linux GOARCH=amd64 $(GO) build -trimpath -ldflags '-s -w' \
			-o $(RELEASE_OUT)/$(RELEASE_DIR)/$$c ./cmd/$$c || exit 1; \
	done
	install -m 0755 '$(DNV_TGT)' $(RELEASE_OUT)/$(RELEASE_DIR)/dnv_tgt
	cp LICENSE $(RELEASE_OUT)/$(RELEASE_DIR)/
	cp dataplane/THIRD_PARTY_NOTICES $(RELEASE_OUT)/$(RELEASE_DIR)/
	cp -r deploy $(RELEASE_OUT)/$(RELEASE_DIR)/
	@printf '%s\n' '$(IMAGE_TAG)' | grep -Eqx '[A-Za-z0-9_][A-Za-z0-9_.-]{0,127}' || { \
		echo "make release: '$(IMAGE_TAG)', from VERSION $(VERSION), is no docker tag" >&2; exit 1; }
	@m=$$(grep -l 'dnv-csi:' $(RELEASE_OUT)/$(RELEASE_DIR)/deploy/*.yaml); \
	[ -n "$$m" ] || { echo "make release: no manifest of deploy/ names the image dnv-csi" >&2; exit 1; }; \
	for f in $$m; do \
		grep -q '^ *image: dnv-csi:' $$f || { \
			echo "make release: $$f names dnv-csi but in no plain image line" >&2; exit 1; }; \
		sed -i 's|^\( *image: dnv-csi:\).*|\1$(IMAGE_TAG)|' $$f || exit 1; \
	done
	tar -C $(RELEASE_OUT) --sort=name --owner=0 --group=0 --numeric-owner \
		--mode=go=rX,u+rw,a-st --mtime=@$$(git log -1 --format=%ct) \
		-cf - $(RELEASE_DIR) | gzip -n > $(RELEASE_OUT)/$(RELEASE_DIR).tar.gz
	cd $(RELEASE_OUT) && sha256sum $(RELEASE_DIR).tar.gz > SHA256SUMS
	@echo "release: $(RELEASE_OUT)/$(RELEASE_DIR).tar.gz and $(RELEASE_OUT)/SHA256SUMS"

clean:
	rm -rf bin _out
