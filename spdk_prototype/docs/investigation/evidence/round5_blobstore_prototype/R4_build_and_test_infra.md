# R4: Build and test infrastructure for SPDK 26.09.0 (blobstore / lvol prototype)

> Carried 2026-12-06 with the investigation record; only references that left the record were
> rewritten (mechanically), nothing else changed. SPDK paths without a prefix mean SPDK's own tree;
> labels: the note atop [README.md](../../README.md).

Scope: how to build SPDK 26.09.0, deploy it into a libvirt/QEMU VM (Ubuntu 26.04), and test
blobstore/lvol changes with unit tests, functional scripts and stock fault-injection bdevs.

Method: code and doc reading only, in the read-only tarball tree
`spdk-26.09` (VERSION `26.09.0`). All `file:line` references
are relative to that tree unless stated otherwise. Nothing was built, installed or run. The tarball
has empty submodule folders (dpdk, isa-l, isa-l-crypto, intel-ipsec-mb, libvfio-user, xnvme, ocf), so
facts about DPDK/ISA-L internals come only from SPDK's makefiles and CHANGELOG. Items marked
**(verify)** could not be checked offline.

Desktop facts checked read-only during this research (no installs): AMD Ryzen AI MAX+ 395 (Zen 5,
has AVX-512: avx512f/dq/ifma), 32 threads, 62 GiB RAM, gcc 13.3, Python 3.12.3, ninja 1.11.1,
jq 1.7, git 2.43, Docker 29.10 with image `ubuntu:24.04`, libvirt 10.0.0. **Missing on the desktop:**
nasm, meson, autoconf, automake, libtool, patchelf, python3-jinja2, and every `-dev` package SPDK
needs (libaio-dev, libssl-dev, uuid-dev, libnuma-dev, libcunit1-dev, libncurses-dev, ...). On the
desktop's 7.0.0-44-generic kernel, `nbd`, `uio_pci_generic` and `nvme-tcp` are in the base
`linux-modules-*` package, not in `-extra`.

---

## 0. Recipe (read this first)

### 0.1 Recommended path

Build in a Docker container whose distro matches the VM (Ubuntu 26.04), at the same absolute path
the tree will have inside the VM. Then rsync the built tree into the VM. Run everything (unit tests
included) only in the VM. Reasons:
- The desktop host has none of the build dependencies, and the task rules out host installs.
- Runtime shared-library SONAMEs and the ASAN runtime (`libasan.so.8`) then match the VM's distro
  and compiler.
- `-march=native` is the default for both SPDK and DPDK (`mk/spdk.common.mk:55,75`;
  `dpdkbuild/Makefile:118`). See 0.3.

Alternative: clone and build inside the VM (Ubuntu 26.04, gcc 15) with the same apt list. This is
the most robust for ABI and CPU features, and costs VM CPU time.

### 0.2 Step by step

```bash
# (desktop) 1. Source: a real git clone with submodules, in a durable folder (/tmp is wiped on reboot)
cd blobstore-prototype
git clone --branch v26.09 https://github.com/spdk/spdk.git spdk
cd spdk && git submodule update --init          # README.md:54-58
SRC=$PWD

# (desktop) 2. Build image. Ubuntu 26.04 matches the VM; ubuntu:24.04 is also present but see 0.3.
#    The ubuntu:26.04 tag exists on Docker Hub and is already in the local Docker cache (pulled
#    2026-12-05). Use a small dedicated build context, not /tmp.
PROTO=blobstore-prototype
mkdir -p $PROTO/docker
cat > $PROTO/docker/Dockerfile.spdk-build <<'EOF'
FROM ubuntu:26.04
ENV DEBIAN_FRONTEND=noninteractive
RUN apt-get update && apt-get install -y --no-install-recommends \
    gcc g++ make pkg-config git ca-certificates file \
    python3 python3-yaml python3-jinja2 python3-tabulate python3-pyelftools meson ninja-build \
    nasm autoconf automake libtool help2man \
    libaio-dev libssl-dev uuid-dev libnuma-dev libcunit1-dev libncurses-dev libkeyutils-dev \
 && rm -rf /var/lib/apt/lists/*
EOF
docker build -t spdk-build:26.04 -f $PROTO/docker/Dockerfile.spdk-build $PROTO/docker

# (desktop) 3. Configure and build, with the same absolute path inside the container.
#    x86-64-v3 is portable to most VM CPU models. Use ARCH=native only if the VM has
#    <cpu mode='host-passthrough'/> (see 0.3).
ARCH=x86-64-v3
docker run --rm --user "$(id -u):$(id -g)" -e HOME=/tmp -e PYTHONDONTWRITEBYTECODE=1 \
  -v "$SRC:$SRC" -w "$SRC" spdk-build:26.04 bash -c "
  ./configure --enable-debug --enable-asan --enable-ubsan \
              --without-nvme-cuse --without-fsdev --without-isal-crypto \
              --without-vhost --without-virtio --without-vmd \
              --target-arch=$ARCH && make -j32"

# (desktop) 4. Deploy: same absolute path inside the VM
rsync -a --delete "$SRC/" vm:"$SRC/"

# (VM) 5. Runtime and test dependencies (package names for 26.04: verify, then check `ldd` output)
sudo apt install -y libaio1t64 libssl3t64 libuuid1 libnuma1 libcunit1 libncurses6 libkeyutils1 \
     libasan8 libubsan1 python3 jq bc fio nvme-cli kmod util-linux iproute2 iptables gdb
ldd $SRC/build/bin/spdk_tgt | grep 'not found'           # must print nothing

# (VM) 6. Hugepages. In a virtio-only VM, touch no PCI device at all:
sudo PCI_ALLOWED=none DRIVER_OVERRIDE=none HUGEMEM=4096 $SRC/scripts/setup.sh
#    or, with QEMU NVMe disks for bdev_nvme (bind only NVMe devices):
sudo DEV_TYPE=NVME HUGEMEM=4096 $SRC/scripts/setup.sh    # or PCI_ALLOWED="0000:00:0a.0 ..."
$SRC/scripts/setup.sh status

# (VM) 7. Unit tests (no root, no hugepages needed)
cd $SRC
test/unit/lib/blob/blob.c/blob_ut -l | less
test/unit/lib/blob/blob.c/blob_ut -s blob_bs_nocopy_extent -t blob_thin_prov_rw
test/unit/lib/lvol/lvol.c/lvol_ut
test/unit/lib/bdev/vbdev_lvol.c/vbdev_lvol_ut -t ut_lvol_hotremove

# (VM) 8. Functional tests (root, hugepages, nbd, fio, jq, bc)
sudo -E ./test/lvol/thin_provisioning.sh
sudo -E NET_TYPE=virt ./test/nvmf/target/nvmf_lvs_grow.sh --transport=tcp

# (desktop) 9. After editing lib/blob, lib/lvol or module/bdev/lvol: re-run step 3 (incremental
#    `make -j32` relinks apps and rebuilds the unit tests), then step 4.
```

### 0.3 What blocks or complicates this

1. **CPU features (host Zen 5 vs VM vCPU).** The default `CONFIG_ARCH=native` (`CONFIG:14`) becomes
   `-march=native` for SPDK (`mk/spdk.common.mk:55,75`) and `-Dcpu_instruction_set=native` for DPDK
   (`dpdkbuild/Makefile:118`). SPDK code also gets `-mno-avx512f` (`mk/spdk.common.mk:78-109`); DPDK
   does not. A binary built on the AVX-512 host can SIGILL in a VM whose CPU model hides AVX-512 or
   other extensions. Fix: either libvirt `<cpu mode='host-passthrough'/>` (then `native` is safe), or
   configure with `--target-arch=x86-64-v3` (or `x86-64-v2`), which sets both SPDK `-march` and DPDK
   `cpu_instruction_set` **(verify that DPDK 25.11's meson accepts this value)**.
2. **Distro mismatch if you build on 24.04 and run on 26.04.** glibc is forward compatible.
   Dynamically linked system libraries are not guaranteed to match: libfuse3 (only if NVMe CUSE stays
   enabled), libaio (`libaio.so.1t64` on 24.04), libssl3, and above all the ASAN/UBSAN runtime, which
   is tied to the compiler version. Build with the VM's distro (container or VM), or at least add
   `--without-nvme-cuse` and avoid sanitizer builds across distros.
3. **`scripts/pkgdep.sh` is a poor fit here.** Upstream CI is Fedora only (`doc/distributions.md:10-45`).
   Ubuntu support is a symlink `scripts/pkgdep/ubuntu.sh -> debian.sh` with almost no version logic.
   It also does the following, and its fragile points are untested on 26.04:
   - creates a pip venv in `/var/spdk/dependencies/pip`;
   - pip-compiles and installs the whole `dev` extra (grpcio-tools, pandas, mypy, ruff, uv, ...);
   - writes `scripts/pkgdep/requirements.txt` into the source tree (`scripts/pkgdep/helpers.sh:32-49`);
   - installs transitional package names such as `libncurses5-dev` (`debian.sh:13-15`).
   Prefer the explicit apt list in 0.2.
4. **gcc 15.** The tree has no gcc-15-specific handling. `-Werror` is off by default (`CONFIG:26`,
   `mk/spdk.common.mk:111-113`, `dpdkbuild/Makefile:145-149`), so new warnings do not fail the build.
   Do not use `--enable-werror`. SPDK compiles with `-std=gnu11` (`mk/spdk.common.mk:368`), so gcc 15's
   C23 default only affects the submodules (ISA-L v2.32.1, ISA-L-crypto v2.26.1, DPDK 25.11:
   `CHANGELOG.md:37-45,523`), which are recent. `EXTRA_DPDK_CFLAGS` is the documented escape hatch
   for DPDK (`dpdkbuild/Makefile:156-162`).
5. **Unit tests.** blob_ut is compiled only if CUnit reports exactly version `2.1-3`; otherwise it is
   skipped with a warning (`test/unit/lib/blob/Makefile:17-23`). Unit tests link `-lcunit` dynamically
   (`mk/spdk.unittest.mk:30`). lvol_ut fakes the whole blobstore and vbdev_lvol_ut fakes lvol (C5), so
   every new external symbol you call from `lib/lvol/lvol.c` or `module/bdev/lvol/vbdev_lvol.c` needs a
   stub in the matching unit test, or it fails to link.
6. **Deterministic race tests.** The unit-test device writes data at submission and only defers the
   completion (`test/unit/lib/blob/bs_dev_common.c:177,276,344,374`), and it has no volatile write
   cache (flush has no data effect, `:300-320`). So "submitted but not yet durable" and FLUSH ordering
   cannot be modeled without extending the harness (C4).
7. **Error-bdev pending injection.** It works only by arrival order per I/O type. It has no LBA
   filter, and WRITE_ZEROES can never be injected. Held I/Os are released only by
   `bdev_error_resume_pending` or a bdev reset, never by delete or hot-remove (E1). `corrupt_data` on
   writes has a bug: it writes at byte offset 0 (E1). None of pending, resume_pending or corrupt_data
   is exercised by upstream tests.
8. The flag is `rpc.py bdev_set_options --no-auto-examine`. There is no `--disable-auto-examine`
   in 26.09 (`python/spdk/cli/bdev.py:28-29`).

---

## A. Build

### A1. `scripts/pkgdep.sh` and `scripts/pkgdep/{ubuntu,debian}.sh`

- **Options** (`scripts/pkgdep.sh:17-30,60-100`): `-a/--all` (sets everything except UADK,
  `:34-45`), `-d/--developer-tools`, `-R/--rbd`, `-r/--rdma`, `-b/--docs`, `-u/--uring`, `--uadk`,
  `-D/--daos`, `-A/--avahi`, `-G/--golang`, `-I/--idxd`, `-l/--lz4`. Must run as root (`:7,14`).
- **Distro detection** (`:111-137`): it sources `/etc/os-release`, then tries
  `scripts/pkgdep/$ID.sh`, then each `$ID_LIKE`. `ubuntu.sh` is a symlink to `debian.sh`
  (`ls -la scripts/pkgdep`). On Linux Mint (`ID=linuxmint`, `ID_LIKE="ubuntu debian"`) it uses
  `ubuntu.sh`. The only version logic: Ubuntu ≤ 20 installs python3.9 (`debian.sh:18-22`); Ubuntu ≥ 23
  is needed for `libaccel-config-dev` with `-I` (`:62-69`). Nothing mentions 24.04 or 26.04
  specifically.
- **Packages always installed** (`scripts/pkgdep/debian.sh`):
  - `:13-15`: `gcc g++ make libcunit1-dev libaio-dev libssl-dev libjson-c-dev libcmocka-dev uuid-dev
    libiscsi-dev libkeyutils-dev libncurses5-dev libncursesw5-dev python3 python3-pip python3-dev unzip
    libfuse3-dev patchelf curl procps pkgconf python3-venv`
  - `:27`: `python3-configshell-fb python3-pexpect` (spdkcli)
  - `:29`: `python3-tabulate`
  - `:31`: `nasm libnuma-dev` (DPDK)
  - `:33`: `autoconf automake libtool help2man` (ISA-L)
  - `:35`: `systemtap-sdt-dev` (USDT)
- **Option-dependent packages:**
  - `-d` (`:36-44`): `git cmake lcov clang sg3-utils pciutils shellcheck abigail-tools bash-completion
    ruby-dev pycodestyle bundler rake python3-paramiko socat fio xfsprogs`, plus astyle 3.1, shfmt and
    markdownlint built or downloaded from source (`scripts/pkgdep/common.sh:273-284`).
  - `-r`: `libibverbs-dev librdmacm-dev` (`:49-52`).
  - `-u`: builds liburing **2.2 from git** into `/usr/lib64` (`common.sh:6-18`); avoid on Ubuntu.
  - `-l`: `liblz4-dev`.
- **pip:** `pkgdep_setup_python_venv` (`scripts/pkgdep/helpers.sh:32-49`):
  - `python3 -m venv --system-site-packages ${PIP_VIRTDIR:-/var/spdk/dependencies/pip}`
  - `pip install -U "pip<26" setuptools wheel pip-tools`
  - `pip-compile --extra dev ... -o scripts/pkgdep/requirements.txt python/pyproject.toml` (this
    writes into the source tree)
  - `pip3 install -r` that file
  - registers the venv's `meson` in `/etc/opt/spdk-pkgdep/paths/export.sh`

  The `dev` extra is `grpcio grpcio-tools ijson jinja2 meson ninja pandas pyelftools python-magic pyyaml
  tabulate ruff mypy build twine uv` (`python/pyproject.toml:61-79`).
- **Side effects:** `scripts/common.sh:552-561` auto-activates that venv and sources `export.sh` in
  every script that sources `scripts/common.sh`: configure (`configure:13`), setup.sh, and the test
  helpers. `dpdkbuild/Makefile:187-194` puts the venv on PATH for the DPDK build. `include/Makefile`
  does not. `scripts/genrpc.py` runs as `#!/usr/bin/env python3` (`scripts/genrpc.py:1`), so **with a
  venv-only install, `make` fails at genrpc.py unless the venv is activated or the system python3
  already has PyYAML and Jinja2** (cloud images often get them through cloud-init; minimal
  containers do not).
  System apt packages (`python3-yaml python3-jinja2 python3-tabulate python3-pyelftools meson
  ninja-build`) avoid this.

### A2. `configure` options and minimal dependencies

`configure` turns `CONFIG` into `mk/config.mk` with `CONFIG_X?=value` entries (`configure:1531-1540`),
so any option can also be overridden on the make command line (README.md:152-158, e.g.
`make CONFIG_WERROR=n`). It also writes `test/common/build_config.sh` (`configure:1551-1554`), which
the test scripts source. Unknown options abort (`configure:769-773`).

| Option | configure line | Default (`CONFIG`) | Effect / notes |
|---|---|---|---|
| `--enable-debug` | 323-325 | `DEBUG=n` (:23) | `-DDEBUG -g3 -O0 -fno-omit-frame-pointer`, so asserts are live. Otherwise `-DNDEBUG -O2 -D_FORTIFY_SOURCE=2` (`mk/spdk.common.mk:306-312`). Also DPDK `--buildtype=debug` (`dpdkbuild/Makefile:26-28`). Enables `SPDK_DEBUGLOG`: `-L blob -L blob_rw -L lvol -L vbdev_lvol -L lvol_rpc` (`include/spdk/log.h:143-203`; components at `lib/blob/blobstore.c:10513-10514`, `lib/blob/request.c:572`, `lib/lvol/lvol.c:20`, `module/bdev/lvol/vbdev_lvol.c:2117`). |
| `--enable-asan` | 329-331 | n (:44) | `-fsanitize=address` (`mk/spdk.common.mk:333-336`). DPDK `-Db_sanitize=address` (`dpdkbuild/Makefile:129-137`). configure probes libasan (`:1140-1147`). Cannot be combined with TSAN (`:890-893`). |
| `--enable-ubsan` | 335-337 | n (:47) | `-fsanitize=undefined` (`mk/spdk.common.mk:338-341`). |
| `--enable-coverage` | 347-349 | n (:41) | `--coverage -fprofile-update=atomic` (`mk/spdk.common.mk:314-317`). .gcda files go to the **absolute build path**, so keep the same path in the VM or set `GCOV_PREFIX`/`GCOV_PREFIX_STRIP`. |
| `--enable-werror` | 397-399 | n (:26) | Leave off for gcc 15. |
| `--disable-unit-tests` | 382-384 | `UNIT_TESTS=y` (:60) | Unit tests are built by default (`test/Makefile:14`). |
| `--disable-tests` | 376-378 | `TESTS=y` (:57) | Functional test helpers: `test/app/bdev_svc`, `test/lvol/esnap`, `test/cpp_headers` (needs g++). Keep. |
| `--with-shared` | 521-523 | n (:152) | Shared `libspdk_*.so` with DPDK/ISA-L rpaths set to absolute paths (`lib/env_dpdk/env.mk:115`, `mk/spdk.common.mk:221-231`). Keep static for relocation. |
| `--target-arch=ARCH` | 317-319 | `native` (:14) | `-march=$ARCH` (`mk/spdk.common.mk:55,75`) and DPDK `cpu_instruction_set` (`dpdkbuild/Makefile:118`). |
| `--with-dpdk[=DIR]` | 409-457 | submodule | Bare form uses pkg-config `libdpdk` and forces `--with-shared` (`:858-864`). SPDK accepts DPDK 24.03/24.07/24.11 and 25.03/25.07/25.11 (`lib/env_dpdk/pci_dpdk.c:70-80`). Default is the submodule (DPDK 25.11, `CHANGELOG.md:523`), built with meson into `dpdk/build` (`dpdkbuild/Makefile:196-219`); configure fails if `dpdk/config/meson.build` is missing (`:821-839`). |
| `--without-nvme-cuse` | 674-676 | `NVME_CUSE=y` (:104) | **Drops the libfuse3 requirement.** configure probe at `:1074-1081`; `-lfuse3` is added to *every* binary while it is on (`mk/spdk.common.mk:404-406`). |
| `--without-fsdev` | 668-670 | `FSDEV=y` (:248) | Optional trim. fsdev needs only `linux/fuse_kernel.h`, not libfuse3 (`lib/fuse_dispatcher/fuse_dispatcher.c:17`). Deprecated in 26.05 (`CHANGELOG.md:293-300`). |
| `--without-iscsi-initiator` | 530-532 | already n (:146) | Only `--with-iscsi-initiator` needs libiscsi (`:1111-1124`). |
| `--without-crypto` | 536-538 | already n (:149) | |
| `--without-isal-crypto` | 609-611 | `ISAL_CRYPTO=y` (:172) | New in 26.09 (`CHANGELOG.md:39-40`). Skips building the isa-l-crypto submodule (`:1348-1389`). |
| `--without-isal` | **does not exist** | `ISAL=y` (:167) | Only `--with-isal[=DIR]` (system ISA-L, requires `--with-shared`, `:1269-1273`). On x86_64 ISA-L is turned off automatically if `nasm` < 2.14 or missing (warning, `:1285-1293`). The isa-l submodule must still be checked out, because the autogen.sh check comes first (`:1278-1283`). ISA-L is configured with autoconf at configure time (`:1320-1346`). |
| `--without-ocf` | 641-644 | already n (:162) | |
| `--without-xnvme` | 578-580 | already n (:134) | |
| `--without-vfio-user` | 566-568 | already n (:130) | Only `--with-vfio-user` needs json-c/cmocka (`:788-801`). |
| `--without-vhost` / `--without-virtio` | 548-550 / 554-556 | y (:124,127) | Optional trims. They remove DPDK vhost/cryptodev/dmadev/hash (`lib/env_dpdk/env.mk:98-101`, `dpdkbuild/Makefile:113-116`). |
| `--without-vmd` | 763-765 | auto y on x86_64 (`:1508-1517`) | Optional trim. |
| `--with-fio[=DIR]` | 612-620 | n, `/usr/src/fio` (:88,92) | Needs a configured and built fio source tree. Incompatible with `--disable-examples` (`:895-898`). |

Auto-detected (no flag; they become runtime dependencies if present on the *build* host):
- libuuid (`:1174-1182`)
- keyutils, which enables the `keyring_linux` module (`:1188-1191`; `mk/spdk.modules.mk:125-128`)
- OpenSSL EVP_MAC (`:1193-1196`)
- lz4 (`:1198-1201`)
- libaio RW flags (`:1203-1209`)
- **libbsd and libarchive via pkg-config, which DPDK then links** (`:905-913`; `lib/env_dpdk/env.mk:130-136`)

**Modules needed here are always built on Linux.** `BLOCKDEV_MODULES_LIST = bdev_kvmalloc bdev_malloc
bdev_null bdev_nvme bdev_passthru bdev_lvol bdev_raid bdev_error bdev_gpt bdev_split bdev_delay
bdev_zone_block blob_bdev blob lvol nvme` (`mk/spdk.modules.mk:7-10`), plus `bdev_aio` with `-laio`
on Linux (`:52-55`). The NVMe-oF target library with the TCP transport is always built (`lib/Makefile:11-13`;
RDMA is optional). spdk_tgt links all modules plus `event_nvmf` (`app/spdk_tgt/Makefile:12-16`);
bdevperf links all modules (`examples/bdev/bdevperf/Makefile:14`).

**Minimal external dependencies** for spdk_tgt + bdevperf + those bdev modules + NVMe-oF/TCP target +
blob/lvol/vbdev_lvol unit tests, with the recommended flags (`--without-nvme-cuse --without-isal-crypto`,
defaults otherwise):

| Need | Why (file:line) | Ubuntu package |
|---|---|---|
| C/C++ toolchain, make, pkg-config | g++ for `test/cpp_headers` (`test/cpp_headers/Makefile:22-31`); configure detection (`configure:187`) | `gcc g++ make pkg-config` |
| PyYAML, Jinja2, tabulate | `include/spdk_internal/rpc_autogen.h` is generated by `scripts/genrpc.py` from `schema/schema.yaml` during `make` (`include/Makefile:28-33`; imports at `scripts/genrpc.py:16-20`) | `python3 python3-yaml python3-jinja2 python3-tabulate` |
| meson, ninja, pyelftools | DPDK submodule build (`dpdkbuild/Makefile:196-219`) | `meson ninja-build python3-pyelftools` |
| nasm ≥ 2.14, autoconf, automake, libtool | ISA-L (`configure:1285-1293,1336-1337`). Optional: without nasm, ISA-L is disabled | `nasm autoconf automake libtool` (+ `help2man`, harmless) |
| libaio | bdev_aio `-laio` (`mk/spdk.modules.mk:52-55`) | `libaio-dev` |
| OpenSSL | always `-lssl -lcrypto` (`mk/spdk.common.mk:375-376`) | `libssl-dev` |
| libuuid | mandatory on Linux: `#error` otherwise (`lib/util/uuid.c:14-16,145`) | `uuid-dev` |
| libnuma | DPDK NUMA support. SPDK then links `-lnuma` (`lib/env_dpdk/env.mk:144-155`) | `libnuma-dev` |
| ncurses (+panel, menu) | `spdk_top` is always built with the apps (`app/Makefile:19-22`; `app/spdk_top/Makefile:14`) | `libncurses-dev` |
| CUnit 2.1-3 | unit tests (`mk/spdk.unittest.mk:30`; blob version check `test/unit/lib/blob/Makefile:17-23`) | `libcunit1-dev` |
| optional: keyutils | `keyring_linux` | `libkeyutils-dev` |
| optional: fio plugin | fio source tree with `config-host.h` (`mk/spdk.fio.mk:14`) | `git clone https://github.com/axboe/fio; ./configure; make` |

Not needed with these flags: libfuse3, libiscsi, libjson-c, libcmocka, rdma-core, liburing, systemtap-sdt-dev.

### A3. What `make` produces, where, and how it links

- Top-level build order: `lib`, `module`, (`shared_lib`), `include`, `examples`, `app`, `test`, ISA-L,
  DPDK, `python` (`Makefile:13-31,40-49,110-115`). Output dirs are created by `build_dir`
  (`Makefile:125-130`).
- **Apps** in `app/` go to `build/bin/` and examples go to `build/examples/` (`mk/spdk.app.mk:12-19`):
  - `build/bin/spdk_tgt`, `nvmf_tgt`, `iscsi_tgt`, `spdk_nvme_perf`, `spdk_nvme_identify`,
    `spdk_nvme_discover`, `spdk_lspci`, `spdk_top`, `spdk_dd`, `spdk_trace`, `spdk_trace_record`
    (`app/Makefile:10-27`)
  - `build/examples/bdevperf`, `build/examples/blobcli`, `build/examples/hello_blob`, `hello_bdev`, ...
- **fio plugins**: `build/fio/spdk_bdev` and `build/fio/spdk_nvme` (`mk/spdk.fio.mk:10`), only with
  `--with-fio` (`app/Makefile:27`).
- **Unit-test binaries** sit next to their sources (`APP = $(TEST_FILE:.c=)`, `mk/spdk.unittest.mk:32`):
  - `test/unit/lib/blob/blob.c/blob_ut`
  - `test/unit/lib/lvol/lvol.c/lvol_ut`
  - `test/unit/lib/bdev/vbdev_lvol.c/vbdev_lvol_ut`
  - `test/unit/lib/blob/blob_bdev.c/blob_bdev_ut`
- **Functional helpers**: `test/app/bdev_svc/bdev_svc`; `test/lvol/esnap/esnap` (a CUnit-based
  integration test, `test/lvol/esnap/Makefile:11-19`).
- **Static by default.** `CONFIG_SHARED=n`:
  - SPDK libraries are `build/lib/libspdk_*.a`, linked `--whole-archive` (`mk/spdk.app_vars.mk:19-25`).
  - DPDK is built `--default-library=static` (`dpdkbuild/Makefile:30-34`) and linked whole-archive
    (`lib/env_dpdk/env.mk:113-116,197-203`).
  - ISA-L is linked as `libisal.a` (`mk/spdk.common.mk:219-226`).
  - So binaries need no SPDK, DPDK or ISA-L `.so` at runtime.
- **Remaining dynamic system libraries** (default config):
  - glibc (`-lrt -lm -ldl -pthread`)
  - `libuuid.so.1`, `libssl.so.3`, `libcrypto.so.3` (`mk/spdk.common.mk:360-377`)
  - `libaio` (`libaio.so.1t64` on the 24.04-based desktop)
  - `libnuma.so.1` (if DPDK built with NUMA, `lib/env_dpdk/env.mk:144-155`)
  - `libfuse3.so.3` **only while NVME_CUSE=y** (`mk/spdk.common.mk:404-406`)
  - `libkeyutils.so.1` if detected (`:413-415`)
  - `liblz4`, `libbsd`, `libarchive` if detected
  - `libasan.so.8` / `libubsan.so.1` for sanitizer builds
  - spdk_top additionally needs `libncurses`/`libpanel`/`libmenu`; unit tests need `libcunit.so.1`
  - libiscsi and libjson-c are **not** linked unless their features are enabled

  Check with `ldd build/bin/spdk_tgt build/examples/bdevperf test/unit/lib/blob/blob.c/blob_ut`.
- Unit tests do not link DPDK unless `UNIT_TEST_LINK_ENV=1` (`mk/spdk.unittest.mk:34-40`). They link
  only `thread trace util log ut` plus dependencies and `libspdk_ut_mock.a` (`:28`;
  `mk/spdk.app_vars.mk:32-36`), and use `--wrap` mocks for `calloc pthread_mutexattr_init
  pthread_mutex_init recvmsg sendmsg writev` (`mk/spdk.mock.unittest.mk:6-27`).

### A4. Compiler and distro notes visible in the tree

- gcc-specific handling present:
  - `include/spdk/queue_extras.h:113-114`: pragma for bogus gcc ≥ 13 `-Wdangling-pointer`.
  - `lib/env_dpdk/env.mk:164-190`: DPDK `-Wno-stringop-overflow -fcommon` (gcc ≥ 10) and
    `-Wno-stringop-overread -Wno-array-bounds` (gcc ≥ 12).
  - `dpdkbuild/Makefile:145-149`: `-Wno-error` unless WERROR.
  - `dpdkbuild/Makefile:156-162`: `EXTRA_DPDK_CFLAGS` "to work around an unsupported compiler version".
  - `scripts/riscv_cross_compile.sh:158`: ncurses C++ bindings fail with GCC 15; this concerns the
    RISC-V cross build only.

  There is no other gcc 14/15 handling.
- `-Werror` is only added with `--enable-werror` (`mk/spdk.common.mk:111-113`).
- C standard: SPDK sources use `-std=gnu11`, C++ uses `-std=c++11` (`mk/spdk.common.mk:368-369`).
  ISA-L and ISA-L-crypto are configured with explicit `CFLAGS="-fPIC -g -O2 ..."` and no `-std`
  (`configure:1337,1383`), so gcc 15 builds them as C23. Their versions (2.32.1 / 2.26.1) are recent
  (`CHANGELOG.md:44-45`) **(verify on gcc 15)**.
- AVX-512: SPDK adds `-mno-avx512f` (plus `-mno-avx10.1*`) when gcc supports AVX-512, to keep
  Valgrind working (`mk/spdk.common.mk:78-109`). DPDK is not covered (see 0.3).
- **Supported distros**:
  - `doc/distributions.md:10-55`: CI uses Fedora (Fedora 40 for VM and container jobs, including
    `unittest-gcc-container-autotest` and `nvmf-tcp-vm-autotest`; Fedora 39 for hardware) and refers
    to github.com/spdk/spdk-ci.
  - README.md:106-109 mentions only Ubuntu 16.04/18.04 for Vagrant (stale).
  - CHANGELOG.md makes no distro or compiler support statement.

### A5. `make install`, DESTDIR, and the Python RPC client

- `make install` builds `all`, then runs every subdirectory's `install` (`Makefile:99-100`):
  - libraries (`.a`, `.pc`) go to `$(DESTDIR)$(libdir)` (`mk/spdk.lib.mk:102-104`; `INSTALL_LIB`,
    `mk/spdk.common.mk:497-500`);
  - headers go to `$(DESTDIR)$(includedir)` (`include/Makefile:9-17,35`);
  - apps that define an install rule go to `$(DESTDIR)$(bindir)` via `INSTALL_APP`, which also runs
    `patchelf --remove-rpath ... || true` (`mk/spdk.common.mk:550-554`; e.g. `app/spdk_tgt/Makefile:41-45`);
  - ISA-L and DPDK are installed into the prefix too (`isalbuild/Makefile:21-22`;
    `dpdkbuild/Makefile:224-227`).
- Prefix: `--prefix` (default `/usr/local`, `CONFIG:11`). `DESTDIR` is honored (`mk/spdk.common.mk:23`).
  Pass it on the make command line (`make install DESTDIR=/stage`) so it is also exported to meson.
  configure only writes `DESTDIR?=` into `mk/cc.flags.mk` (`configure:1548`).
- **Not useful for test deployment:**
  - Examples such as bdevperf have no install rule. `mk/spdk.app.mk:30` defines `install: empty_rule`
    and `examples/bdev/bdevperf/Makefile` adds nothing.
  - Unit tests and test scripts are not installed.
  - The python step runs `uv pip install --system --prefix=$(DESTDIR)$(CONFIG_PREFIX) python/`
    (`python/Makefile:33-35`), which needs `uv` (only present in the pkgdep venv).

  **Deploy by copying the built tree** (same absolute path recommended).
- **RPC client**:
  - `scripts/rpc.py` inserts `<tree>/python` into `sys.path` (`scripts/rpc.py:18`) and imports only
    the standard library (`python/spdk/rpc/client.py:5-13`; methods are dispatched dynamically,
    `client.py:224-232`). So no pip install and no PYTHONPATH are needed when run from the tree.
  - `spdk/version.py` is generated by `make` but is optional (`python/spdk/__init__.py:5-9`).
  - Default socket `/var/tmp/spdk.sock`; `-s <sock>`, `-t <timeout>`, `-r <retries>`
    (`scripts/rpc.py:36-46`).
  - `examples/bdev/bdevperf/bdevperf.py` appends `../../../python` to its path (`bdevperf.py:13-20`).
  - The test framework exports `PYTHONPATH=$rootdir/python` (`test/common/autotest_common.sh:198`).
  - A PyPI package `spdk` with `spdk-rpc` exists (`python/pyproject.toml:43-47`) but is unnecessary.

---

## B. Running in a VM

### B1. `scripts/setup.sh`

- **Modes** (`scripts/setup.sh:22-52`; dispatch `:996-1010`):
  - `config` (default): bind devices and allocate hugepages.
  - `reset`: rebind devices to their original kernel drivers using the modalias (`collect_driver`,
    `:348-367`; `reset_linux_pci` `:649-668`), remove `spdk*map_*` hugepage files and `/run/.spdk*`
    (`:670-678`). **Hugepages stay allocated.**
  - `status`: hugepages per node, plus every SPDK-capable device with driver and block devices
    (`:680-760`).
  - `cleanup`: remove orphaned `/dev/shm`, `/var/tmp/spdk_*lock*` and `/var/run/dpdk/spdk*` files,
    and **set `nr_hugepages=0`** (`:453-501,999-1001`).
  - `interactive`, `help`.
- **Hugepages** (`set_hp` `:913-929`; `configure_linux_hugepages` `:532-608`; `check_hugepages_alloc`
  `:503-525`):
  - `HUGEMEM` in MB, default **2048** (`:941`).
  - `NRHUGE` defaults to `ceil(HUGEMEM / hugepagesz)` and overrides HUGEMEM.
  - `HUGEPGSZ` defaults to the system default page size.
  - `HUGENODE` targets NUMA nodes.
  - `CLEAR_HUGE=yes` frees first. `SHRINK_HUGE=yes` allows shrinking (otherwise a larger existing
    allocation is kept). `SKIP_HUGE=yes`.
  - `PERSIST_HUGE=yes` writes `vm.nr_hugepages` to `/usr/local/lib/sysctl.d/99-spdk.conf` (`:20,563-572`).
  - If no hugetlbfs is mounted, it mounts one at `/mnt/huge` (`:547-554`).
- **Driver selection** (`configure_linux_pci` `:381-451`):
  - `DRIVER_OVERRIDE=none` unbinds only. `DRIVER_OVERRIDE=<driver or .ko path>` forces a driver.
  - Otherwise `vfio-pci` if an IOMMU is present or vfio `enable_unsafe_noiommu_mode=Y`
    (`scripts/common.sh:125-129`), else `uio_pci_generic`, else an in-tree igb_uio if built.
  - If none is available it prints "No valid drivers found" and **returns 1; under `set -e` the script
    aborts before allocating hugepages**, even with `PCI_ALLOWED=none`. `DRIVER_OVERRIDE=none` avoids this.
  - **A plain libvirt VM has no vIOMMU, so it gets `uio_pci_generic`.** DPDK then needs physical
    addresses: SPDK forces `--iova-mode=pa` in VMs without a suitable IOMMU
    (`lib/env_dpdk/init.c:581-600`), so the SPDK processes must run as root.
- **Device selection** (`collect_devices` `:285-346`; `map_supported_devices` `scripts/common.sh:434-483`):
  - Device classes: NVMe (class 0x010802), I/OAT, DSA, IAA, VMD, AE4DMA, and **virtio**: blk legacy
    and modern 0x1001/0x1042, scsi 0x1004/0x1048, **fs 0x105A**, vhost-user 0x1017
    (`include/spdk/pci_ids.h:107-113`). virtio-net is not matched.
  - `PCI_ALLOWED` / `PCI_BLOCKED` (space-separated full BDFs; `PCI_ALLOWED="none"` blocks all;
    BLOCKED wins) via `pci_can_use` (`scripts/common.sh:17-37`). `NVME_ALLOWED` is appended
    (`setup.sh:945-947`). `SKIP_PCI=1` means `PCI_ALLOWED=none` (`:949-951`).
  - `DEV_TYPE=NVME|VIRTIO|...` restricts the class (`:100-103`).
  - NVMe and virtio devices are skipped if any of their block devices has a holder, a mountpoint, or
    a partition-table signature (`blkid -s PTTYPE`; SPDK GPT and `SPDK_TEST` GPT labels are ignored)
    (`get_used_bdf_block_devs` `:247-283`, `verify_bdf_block_devs` `:369-379`, `block_in_use`
    `scripts/common.sh:380-408`). If `lsblk` is missing, the device counts as in use.
- **Does it touch virtio-blk boot disks?** The mounted root disk is reported "Active devices: ...,
  so not binding" and left alone. **Two caveats:**
  - A *blank* extra virtio-blk or virtio-scsi disk (no mount, no partition table, not held) **is
    unbound and given to uio_pci_generic**.
  - A **virtio-fs** device has no block device (`get_block_dev_from_bdf`, `scripts/common.sh:514-527`),
    so it always looks unused and **will be stolen even while mounted**. This matters if you share the
    build tree into the VM with virtiofs.

  Always pass `PCI_ALLOWED=<nvme BDFs>`, `DEV_TYPE=NVME`, or `PCI_ALLOWED=none`.
- With a QEMU NVMe disk, bind it and attach in SPDK:
  `rpc.py bdev_nvme_attach_controller -b Nvme0 -t PCIe -a 0000:00:0a.0`, or generate config with
  `scripts/gen_nvme.sh --json-with-subsystems`. QEMU arguments used by SPDK's Vagrantfile
  (`scripts/vagrant/Vagrantfile:157,186,222-226`):
  `-device nvme,id=nvme-0,serial=12340 -drive format=raw,file=IMG,if=none,id=nvme-0-drive0
  -device nvme-ns,drive=nvme-0-drive0,bus=nvme-0,nsid=1,logical_block_size=4096,physical_block_size=4096`.
  With libvirt 10.0, pass these through `<qemu:commandline>` **(verify)**.

### B2. Hugepages without setup.sh

`echo 2048 | sudo tee /proc/sys/vm/nr_hugepages` gives 2048 × 2 MiB = 4 GiB. Check that a hugetlbfs
is mounted with `mount | grep hugetlbfs` (systemd normally mounts `/dev/hugepages`). This is the
safest choice in a virtio-only VM.

Budget per SPDK process: the iobuf pools alone take about 196 MiB by default (8192 × 8 KiB small +
1024 × 132 KiB large, `lib/thread/iobuf.c:12-24`). Malloc bdevs also come from DPDK memory
(`module/bdev/malloc/bdev_malloc.c:926`). Plan for 0.5-1 GiB plus malloc sizes per process. The lvol
scripts use 128 MiB malloc bdevs (`test/lvol/common.sh:6-7`).

### B3. Several SPDK processes in one VM

| Concern | How | Reference |
|---|---|---|
| DPDK shared memory | Default `shm_id=-1` uses `--file-prefix=spdk_pid<pid>` and `--no-shconf`, so processes are isolated automatically. `-i N` uses `--file-prefix=spdkN` **and `--proc-type=auto`**: a second process with the same N becomes a DPDK *secondary* and shares memory. Use distinct `-i` values or none. Trace shm also keys on `-i` or the pid. | `lib/event/app.c:362,581-583`; `lib/env_dpdk/init.c:26,349-354,645-660` |
| Memory | `-s/--mem-size N` passes `-m N` to DPDK, which **preallocates** N MB. It is not a hard cap in dynamic memory mode. The total of all processes must fit in the hugepages. Default is -1: allocate on demand. | `lib/event/app.c:30,1195-1196`; `lib/env_dpdk/init.c:421-426` |
| RPC socket | `-r /var/tmp/<name>.sock` on the app, `rpc.py -s /var/tmp/<name>.sock` on the client. bdevperf has no RPC server unless `-z` (default socket) or `-r` is given. | `lib/event/app.c:1183`; `examples/bdev/bdevperf/bdevperf.c:3060-3075` |
| CPU cores | `-m 0x1`, `-m 0x2`, ... (or `--lcores`). Each claimed core takes `/var/tmp/spdk_cpu_lock_NNN`; overlapping masks fail with "Cannot create lock on core N" unless `--disable-cpumask-locks`. | `lib/event/app.c:812-860,984-985,1167-1176` |
| PCI | `-u/--no-pci` for processes that need no PCI device (TCP initiators, malloc/aio-only targets); it also disables vtophys. `-A/-B` allow and block lists. NVMe devices are guarded by `/var/tmp/spdk_pci_lock_<bdf>`. | `lib/event/app.c:1205-1207`; `lib/env_dpdk/init.c:447-453`; `lib/env_dpdk/pci.c:1085` |
| Hugetlbfs | `--huge-dir <mount>` per process if wanted | `lib/event/app.c:1192` |

Example (two processes):

```bash
sudo build/bin/spdk_tgt -m 0x1 -r /var/tmp/tgt.sock -s 1024 &
sudo build/examples/bdevperf -m 0x2 -r /var/tmp/bdevperf.sock -s 1024 --no-pci -z -q 32 -o 4096 -w randwrite -t 30 &
```

### B4. `--wait-for-rpc`, `framework_start_init`, auto-examine

- `--wait-for-rpc` starts the RPC server in the STARTUP state (`lib/event/app.c:1185`). Only
  `SPDK_RPC_STARTUP` methods are accepted, for example `bdev_set_options` (`lib/bdev/bdev_rpc.c:78`)
  and `iobuf_set_options`. Then `framework_start_init` (`lib/event/app.c:1608`) initializes the
  subsystems, and `framework_wait_init` (`:1648`) blocks until they are ready. The upstream pattern
  is `test/json_config/json_config_with_delay.sh:24-46`.
- **Disable auto-examine:** `rpc.py bdev_set_options --no-auto-examine`. It is a
  `BooleanOptionalAction` (`--auto-examine` / `--no-auto-examine`, `python/spdk/cli/bdev.py:24-30`)
  that maps to JSON `bdev_auto_examine` (`lib/bdev/bdev_rpc.c:31-41`; default true
  `lib/bdev/bdev.c:154`). There is no `--disable-auto-examine` in 26.09. The CHANGELOG notes the
  boolean-flag modernization (`CHANGELOG.md:561-563`).
- With auto-examine off, **no module examines a bdev** (neither examine_config nor examine_disk)
  unless it is on the allowlist (`bdev_ok_to_examine`, `lib/bdev/bdev.c:714-729`). Trigger tasting
  explicitly with `rpc.py bdev_examine -b <bdev>` (`lib/bdev/bdev_rpc.c:134`), then
  `rpc.py bdev_wait_for_examine` (`:105`).

```bash
sudo build/bin/spdk_tgt -m 0x1 -r /var/tmp/tgt.sock --wait-for-rpc &
scripts/rpc.py -s /var/tmp/tgt.sock -r 50 bdev_set_options --no-auto-examine
scripts/rpc.py -s /var/tmp/tgt.sock framework_start_init
scripts/rpc.py -s /var/tmp/tgt.sock framework_wait_init
scripts/rpc.py -s /var/tmp/tgt.sock bdev_aio_create /data/base.img aio0 4096
scripts/rpc.py -s /var/tmp/tgt.sock bdev_examine -b aio0      # lvol module now tastes aio0
```

JSON-config equivalent (`-c/--json`, `lib/event/app.c:1182`): put
`{"method":"bdev_set_options","params":{"bdev_auto_examine":false}}` first in the `"bdev"`
subsystem config; startup-state RPCs are applied before init (`lib/init/json_config.c:411,487`).
`rpc.py save_config` (`python/spdk/cli/misc.py:30`) prints the live configuration in this format.

### B5. Running without hugepages (`--no-huge`)

`sudo build/bin/spdk_tgt --no-huge -s 2048 --no-pci -m 0x1 -r /var/tmp/tgt.sock`

Requirements and limits (`lib/env_dpdk/init.c:340,429-431,455-481,634-640`; `lib/env_dpdk/memory.c:1895,1981-1983`):
- `-s` is mandatory ("Disabling hugepages requires specifying how much memory ...").
- It cannot be combined with `--huge-dir`, `-R/--huge-unlink`, `-g/--single-file-segments` or
  `--iova-mode=pa`.
- SPDK adds `--no-huge --legacy-mem --iova-mode=va`, so the whole `-s` pool is preallocated from
  ordinary anonymous memory. It is not physically contiguous, and `--match-allocations` is dropped.
- **There is no device DMA through uio** (that path needs PA), so use `--no-pci` and only
  malloc/aio/null/lvol bdevs and NVMe-oF TCP.
- Every pool (iobuf, malloc bdevs, bdev_io) must fit inside `-s`.
- The autotest knob is `SPDK_TEST_NO_HUGE=1`, giving `NO_HUGE=(--no-huge -s 1024)`. It is applied only
  through `run_app`/`run_app_bg` and the nvmf app arguments (`test/common/autotest_common.sh:184-185,315-318,1595-1607`;
  `test/nvmf/common.sh:32`). The lvol scripts start `spdk_tgt` directly, so they ignore it.

---

## C. Unit tests (blob, lvol, vbdev_lvol)

### C1. Build

- Built by default (`CONFIG_UNIT_TESTS=y`, `CONFIG:60`; `test/Makefile:14`; directories in
  `test/unit/lib/Makefile:9-17`, `test/unit/lib/bdev/Makefile:9`).
- Each test is a single `.c` file that **`#include`s the code under test**, so tests are white-box and
  can call static functions:
  - `blob_ut.c:13-21`: `common/lib/ut_multithread.c`, `../bs_dev_common.c`, `thread/thread.c`,
    `blob/blobstore.c`, `blob/request.c`, `blob/zeroes.c`, `blob/blob_bs_dev.c`, `esnap_dev.c`,
    `ext_dev.c`.
  - `lvol_ut.c:14-15`: `lvol/lvol.c`.
  - `vbdev_lvol_ut.c:10-13`: `bdev/lvol/vbdev_lvol.c`, `unit/lib/json_mock.c`.
- `.d` dependency files make a change to `lib/blob/blobstore.c` rebuild `blob_ut`
  (`mk/spdk.common.mk:424-430`). They need `build/lib/libspdk_{thread,trace,util,log,ut,ut_mock,...}.a`
  from a prior top-level `make` (`mk/spdk.unittest.mk:28-48`).
- Incremental targets:
  - `make -C test/unit/lib/blob/blob.c`
  - `make -C test/unit/lib/lvol/lvol.c`
  - `make -C test/unit/lib/bdev/vbdev_lvol.c`
  - The top-level `make -j32` also rebuilds `libspdk_blob.a` / `libspdk_lvol.a` /
    `libspdk_bdev_lvol.a` and relinks spdk_tgt and bdevperf.
- Unit-test CFLAGS add `-DSPDK_UNIT_TEST=1 -ffunction-sections`; LDFLAGS add `-Wl,--gc-sections`
  (`mk/spdk.unittest.mk:21-26`).
- **blob_ut is built only when CUnit's `CU_VERSION` is exactly `2.1-3`.** Otherwise there is a
  warning and no binary (`test/unit/lib/blob/Makefile:17-23`), and `unittest.sh` silently skips it
  (`test/unit/unittest.sh:36-43`).

### C2. Running, and selecting a suite or test

- All unit tests: `./test/unit/unittest.sh` (README.md:92-101).
  - It is `set -xe` and sources `test/common/autotest_common.sh`, which creates `$rootdir/../output`
    and `/var/tmp/asan_suppression_file`.
  - It runs every group: `unittest_bdev` includes `vbdev_lvol_ut` (`:19-34`), `unittest_blob` (`:36-43`,
    run at `:206`), `unittest_lvol` (`:224`).
  - It has no option to select a subset.
  - It uses valgrind automatically if installed and not an ASAN build (`:160-168`); override with
    `valgrind=''`.
- **Run binaries directly instead.** All use `spdk_ut_run_tests` (`lib/ut/ut.c:200-235`), which accepts:
  - `-l/--list`: list suites and tests;
  - `-s/--suite NAME`: run one suite;
  - `-t/--test NAME`: run one test. `-t` without `-s` is allowed only when there is a single suite
    (`lib/ut/ut.c:23-35,121-173`).

  The exit code is the number of failures. No root, hugepages or devices are needed.
- blob_ut registers the same tests under 4 suite kinds × 5 device configurations
  (`blob_ut.c:10530-10666`):
  - Suite kinds:
    - `blob_<cfg>`: no setup.
    - `blob_bs_<cfg>`: a fresh blobstore in `g_bs` (`suite_bs_setup`, `:10366-10376`).
    - `blob_blob_<cfg>`: plus an open blob in `g_blob`.
    - `blob_esnap_bs_<cfg>`: esnap-capable bs, cluster size 4 × phys block (`:10378-10393`).
  - `<cfg>` ∈ `nocopy_noextent`, `nocopy_extent`, `nocopy_extent_16k_phys`, `copy_noextent`,
    `copy_extent` (`:10474-10523`): `g_dev_copy_enabled`, `g_use_extent_table`, `g_phys_blocklen`.
    Thin-provisioning work should mostly target the `*_extent` configurations; that is the lvol default.
  - `main` allocates 2 simulated threads and sets thread 0 (`:10668-10669`).
- lvol_ut and vbdev_lvol_ut have one suite, `"lvol"`, and one thread (`lvol_ut.c:3558-3614`,
  `vbdev_lvol_ut.c:2078-2120`).

```bash
test/unit/lib/blob/blob.c/blob_ut -l
test/unit/lib/blob/blob.c/blob_ut -s blob_bs_copy_extent -t blob_thin_prov_alloc_extpage_concurrently
test/unit/lib/blob/blob.c/blob_ut -s blob_nocopy_extent -t blob_create_snapshot_power_failure
test/unit/lib/lvol/lvol.c/lvol_ut -t lvol_create_thin_provisioned
test/unit/lib/bdev/vbdev_lvol.c/vbdev_lvol_ut -t ut_lvol_examine_disk
valgrind --leak-check=full --error-exitcode=2 test/unit/lib/blob/blob.c/blob_ut -s blob_bs_nocopy_extent   # non-ASAN builds
```

### C3. The blobstore test device (`test/unit/lib/blob/bs_dev_common.c`)

- Backing store: one global 64 MiB buffer `g_dev_buffer`, 4096-byte blocks (`:11-14,18`), allocated
  in `main` (`blob_ut.c:10671`). Any I/O beyond 64 MiB hits `SPDK_CU_ASSERT_FATAL` (`:141,175`), so
  grow tests set a larger `blockcnt` only with `clear_method=BS_CLEAR_WITH_NONE` and never write past
  64 MiB (`blob_ut.c:3114-3133`). For grow-plus-I/O tests, start with a smaller `dev->blockcnt` and
  grow up to 64 MiB.
- Statistics: `g_dev_write_bytes`, `g_dev_read_bytes`, `g_dev_copy_bytes` (`:19-21`), used to assert
  exact metadata I/O.
- **Unmap zeroes** the range (`memset 0`, `:322-350`). **Write_zeroes zeroes** it and counts as written
  bytes (`:352-381`). **Flush has no data effect.** It only counts toward power-failure thresholds
  (`:300-320`), so there is no volatile write-cache model.
- `copy` exists only when `g_dev_copy_enabled`. It runs a synchronous memcpy and calls the callback
  inline, with no power-failure accounting (`:390-402,424`).
- **Power-failure injection** (`:28-83`):
  - `struct spdk_power_failure_thresholds {general, read, write, unmap, write_zero, flush}`;
    `dev_set_power_failure_thresholds()`, `dev_reset_power_failure_event()`,
    `dev_reset_power_failure_counters()`.
  - Each op increments its counters. Once a counter reaches its threshold, that op and **every later
    op** of that kind (or any op, for `general`) does not touch the buffer, and `g_power_failure_rc = -EIO`.
  - `g_power_failure_rc` is global and sticky, and completions read it **at completion time**
    (`dev_complete_cb`, `:106-112`). An I/O that was applied before the cut but completes after it
    therefore reports `-EIO`. The model is "everything after the Nth I/O is lost": no reordering, no
    torn writes, no lost-but-acked cache.
- No other device error hook exists. Other failure tools:
  - `MOCK_SET(fn, val)` / `MOCK_ENQUEUE` / `MOCK_CLEAR` (`include/spdk_internal/mock.h:48-78`), for
    example `MOCK_SET(calloc, NULL)` in `blob_rw_verify_iov_nomem` (`blob_ut.c:1681-1713`) and
    `MOCK_SET(spdk_zmalloc, NULL)` (`:2895,3399`).
  - Wrapped symbols are listed in `mk/spdk.mock.unittest.mk:6-12`.

### C4. Simulated threads, deferred completions, determinism

- `test/common/lib/ut_multithread.c`:
  - `allocate_threads(n)` creates n `spdk_thread`s (`:49-71`); `set_thread(i)` switches the current
    thread (`:37-47`).
  - `poll_threads()` polls all threads until idle (`:171-185`).
  - `poll_thread(i)` polls one thread until idle, up to 8 messages per poll iteration (`:146-169`;
    `lib/thread/thread.c:34,857-876`).
  - **`poll_thread_times(i, n)` runs n polls with `max_msgs=1`, so at most one message per poll**
    (`:112-144`). This is the stepping primitive.
- Time is virtual: `spdk_get_ticks()` returns a counter, `spdk_get_ticks_hz()` is 1 MHz, and
  `spdk_delay_us(us)` advances the counter (`test/common/lib/test_env.c:526-549`). Timed pollers fire
  after `spdk_delay_us` + `poll_threads`.
- How device completions are deferred:
  - Every dev op does its memcpy immediately and then
    `spdk_thread_send_msg(spdk_get_thread(), dev_complete, cb_args)` (`bs_dev_common.c:151,183,234,285,319,349,380`).
    The completion is therefore **a message on the submitting thread**, and not polling that thread
    holds it.
  - Metadata ops run on the md thread (thread 0, where the bs was created). Data I/O can be issued
    from thread 1 (`set_thread(1)` + `spdk_bs_alloc_io_channel`). Interleavings come from stepping each
    thread with `poll_thread`/`poll_thread_times`. See `blob_thin_prov_update_extpage_ordered`
    (`blob_ut.c:5357-5435`: `poll_thread(1); poll_thread_times(0, 2); ... poll_thread_times(0,1);
    poll_thread_times(1,1)`) and `blob_snapshot_freeze_io` (`:912-982`: `poll_thread_times(0, 5)`
    stops right after the freeze).
- **Global completion hold:** `g_scheduler_delay = true` makes `dev_complete` queue its callback in
  `g_scheduled_ops`. `_bs_flush_scheduler(n)` releases the queue in n FIFO rounds
  (`test/unit/lib/blob/bs_scheduler.c:8-61`, wired in at `bs_dev_common.c:114-118`). **No existing test
  uses it**, and it holds all completions without selection.
- **Gaps for deterministic race tests**, which need harness changes in `bs_dev_common.c`:
  1. There is no way to hold one specific I/O (by LBA, op, or sequence number) while others proceed.
     Add a predicate that parks matching `cb_args` in a list, plus a release function.
  2. Data lands in `g_dev_buffer` at **submission**, so a held completion plus a simulated crash
     (`ut_bs_dirty_load`, `blob_ut.c:259-275`, which calls `bs_free()` without unload and reloads from
     the buffer) still sees the write. The publish-before-persist window in `blob_insert_cluster`
     (another write to the same cluster acked before the extent-page/md write is durable) is
     **invisible** with the stock device. Model "not durable until completion" by deferring the memcpy
     of held writes until release, or dropping it at crash time.
  3. No volatile cache, so FLUSH/FUA ordering cannot be tested. Add a write-back cache mode in which
     writes stay in a pending list until a flush completes, and crash = discard the pending list.

### C5. lvol_ut and vbdev_lvol_ut specifics

- **lvol_ut** replaces the blobstore entirely: its own `struct spdk_blob`/`struct spdk_blob_store` and
  hand-written `spdk_bs_*`/`spdk_blob_*` fakes that complete synchronously with injectable rc globals
  (`g_resize_rc`, `g_inflate_rc`, `g_remove_rc`, ...) (`test/unit/lib/lvol/lvol.c/lvol_ut.c:16-120`).
  It has 9 `DEFINE_STUB`s, for example `spdk_bs_grow_live` (`:39-40`). It tests lvol.c logic only: no
  I/O and no metadata layout.
- **vbdev_lvol_ut** stubs and fakes the lvol and bdev APIs (`DEFINE_STUB` at `vbdev_lvol_ut.c:43-63`
  plus hand-written fakes).
- So **any new blob API called from lvol.c, or any new lvol or bdev API called from vbdev_lvol.c,
  must get a fake or stub in the corresponding unit test, or it fails to link**. Blob-level behavior
  belongs in blob_ut.
- Full-stack deterministic integration template: `test/lvol/esnap/esnap.c`. It includes the real
  `bdev/bdev.c`, `lvol/lvol.c`, `bdev/malloc/bdev_malloc.c`, `bdev/lvol/vbdev_lvol.c`, `accel/accel_sw.c`
  and `bdev/part.c`; links the blob, blob_bdev and bdev_aio libraries; runs on simulated threads and
  creates real aio bdevs (`esnap.c:5-21,372,774-811`; `test/lvol/esnap/Makefile:11-19`). Binary:
  `test/lvol/esnap/esnap`. No hugepages are needed.

### C6. Best templates in `blob_ut.c`

| Purpose | Test (suite kind) | Why it is a good template |
|---|---|---|
| Thin-provisioning allocation | `blob_thin_prov_write_count_io` (`blob_*`, `:4682-4834`) | Own bs with a tiny cluster (4 × phys block). Asserts exact device write bytes per first-write allocation, per extent page, after unmap and after re-allocation, for both md formats. |
| | `blob_thin_prov_alloc` (`blob_bs_*`, `:4418-4506`), `blob_insert_cluster_msg_test` (`:4509-4574`) | Resize and sync without allocation, `ut_bs_reload`. The second calls internal `bs_allocate_cluster()` and `blob_insert_cluster_on_md_thread()` directly. |
| Power failure | `blob_create_snapshot_power_failure` (`blob_*`, `:7173-7281`) | The canonical loop: `thresholds.general_threshold = 1..N`; run op; `dev_reset_power_failure_event()`; `ut_bs_dirty_load()`; check invariants (used_clusters bits, parent/clone relations, xattrs) until the op succeeds. Same shape: `blob_delete_snapshot_power_failure` (`:7059-7170`), `blobstore_clean_power_failure` (`:7000-7056`). |
| Multi-thread allocation | `blob_thin_prov_rw` (`blob_bs_*`, `:4577-4679`) | A write on thread 1 allocates via a message to md thread 0 while thread 0 writes the same cluster. Asserts `free_clusters-1` then `-2` before polling and `-1` after (the loser releases its claim), plus exact byte counts. |
| | `blob_thin_prov_alloc_extpage_concurrently` (`:5438-5507`), `blob_thin_prov_update_extpage_ordered` (`:5357-5435`), `blob_thin_prov_unmap_update_extpage_ordered` (`:5280-5354`) | Concurrent extent-page allocation; message-level stepping with `poll_thread`/`poll_thread_times` and inspection of `blob->cluster_op_queue` / `bs_channel->pending_free_cluster`. |
| Snapshot | `blob_snapshot_freeze_io` (`blob_bs_*`, `:912-982`) | Stops a snapshot mid-way (`poll_thread_times(0, 5)`), issues I/O while frozen, checks queuing. Also `blob_snapshot` (`:776`), `blob_snapshot_rw` (`:5606`). |
| Grow | `bs_grow_live` / `bs_grow_live_size` (`blob_*`, `:3104-3200`), `bs_grow_live_no_space` (`:3203-3291`), `bs_test_grow` (`:3294-3369`), `bs_load_after_failed_grow` (`:2730-2854`) | Change `dev->blockcnt`, call `spdk_bs_grow_live`/`spdk_bs_grow`, inspect the super block and used-cluster mask in `g_dev_buffer`. The last one emulates a crash mid-grow by editing on-disk metadata. |
| Dirty shutdown | `blob_dirty_shutdown` (`:3865`), `bs_load_iter_test` (`:5525-5603`) | `bs_free()` and reload. |

---

## D. Functional tests (`test/lvol/*.sh` and related)

### D1. Structure

- Every script sources `test/common/autotest_common.sh`, `test/lvol/common.sh`, and usually
  `test/bdev/nbd_common.sh`. It starts `$SPDK_BIN_DIR/spdk_tgt &` with default core 0 and default
  socket `/var/tmp/spdk.sock`, sets a trap, calls `waitforlisten $spdk_pid`, runs
  `run_test "<name>" <function>` for each case, and ends with `killprocess`. Examples:
  `thin_provisioning.sh:227-238`, `tasting.sh:163-173`, `hotremove.sh:206-219`. `resize.sh:210` and
  `snapshot_clone.sh:931` `modprobe nbd`.
- `test/lvol/lvol.sh:14-23` runs all of them in order: basic, resize, hotremove, tasting,
  snapshot_clone, rename, thin_provisioning, `esnap/esnap`, external_snapshot, external_copy.
- `test/lvol/common.sh`:
  - constants (`:6-14`): `MALLOC_SIZE_MB=128`, `MALLOC_BS=512`, `AIO_SIZE_MB=400`, `AIO_BS=4096`,
    `LVS_DEFAULT_CLUSTER_SIZE_MB=4`;
  - helpers `get_bdev_jq`/`get_lvs_jq` (via `rpc_cmd_simple_data_json`), `check_leftover_devices`,
    `round_down`, `run_fio_test FILE OFFSET SIZE RW PATTERN [EXTRA]` (fio with `--direct=1` and
    pattern verify), `calc` (bc) (`:16-58`).
- `test/common/autotest_common.sh` helpers:
  - `rpc_cmd`: talks to a persistent `rpc.py --server` coprocess started at source time
    (`:339-347,558-588`); per-response timeout `RPC_PIPE_TIMEOUT`, default 15 s.
  - `waitforlisten PID [SOCK] [RETRIES]`: polls `rpc_get_methods` every 0.5 s, 100 retries
    (`:838-873`).
  - `killprocess PID`: SIGTERM and wait (`:956-987`).
  - `NOT cmd`: expect failure (`:647-676`).
  - `run_test NAME cmd...`: banner, timing, completion log (`:1108-1151`).
  - `timing_enter/exit` (`:678-745`).
  - `waitforbdev`, `waitfornbd` (`:875-919`); `run_app`/`run_app_bg` add `NO_HUGE` (`:1595-1607`).
- Side effects of sourcing:
  - creates `$rootdir/../output` (`:39-46`);
  - writes `/var/tmp/asan_suppression_file` (`:211-251`);
  - sets `ASAN_OPTIONS`/`UBSAN_OPTIONS`/`LSAN_OPTIONS` (`:206-251`);
  - needs about 2 GiB of free test storage in testdir or /tmp (`set_test_storage`, `:349-416,2022`);
  - xtrace is on unless `SPDK_AUTOTEST_X=false` (`:145-146,2030-2035`).

### D2. What exists

| Area | Script / test | Notes |
|---|---|---|
| Thin provisioning | `test/lvol/thin_provisioning.sh`: `test_thin_lvol_check_space`, `_check_zeroes`, `_check_integrity`, `_resize`, `test_thin_overprovisioning` (`:14-236`) | malloc 128M/512B; nbd + fio with pattern verify; free-cluster accounting via `bdev_lvol_get_lvstores` |
| Snapshot / clone | `test/lvol/snapshot_clone.sh` (`:12-949`: compare, snapshot with IO, snapshot of snapshot, relations, inflate, decouple, readonly, delete with clone/snapshot, delete ordering, set_parent variants); `external_snapshot.sh`; `esnap/esnap.c` | nbd + fio |
| Lvol resize | `test/lvol/resize.sh` (`:13-219`, including resize under IO) | |
| **Lvstore grow** | Not under `test/lvol`. `test/blobstore/blobstore_grow/blobstore_grow.sh` (`:12-48`: `bdev_svc`, raid concat of mallocs grown 1→2→3, with a thin lvol present); `test/blobstore/blobstore_grow/max_growable.sh` (aio file `truncate` + `bdev_aio_rescan` + `bdev_lvol_grow_lvstore`, `:23-57`); **`test/nvmf/target/nvmf_lvs_grow.sh`** (`:14-103`: grow while bdevperf does randwrite over NVMe-oF/TCP; `lvs_grow_dirty` does `kill -9` of the target, restarts, re-creates the aio bdev and checks cluster counts, `:72-89`) | The best grow-under-IO and crash-reload template |
| Hot-remove of base | `test/lvol/hotremove.sh`: `test_hotremove_lvol_store_base[_with_lvols]` (`:68-101`: `bdev_malloc_delete` under lvs/lvol, lvs and lvol disappear), `test_unregister_lvol_bdev` (`:157`) | 26.01: `spdk_bs_unload()` returns -EIO on hot-removed devices (`CHANGELOG.md:515-516`) |
| Tasting after restart | `test/lvol/tasting.sh`: `test_tasting` (`:12-126`: create lvols on 2 aio files, `killprocess`, restart `spdk_tgt`, re-create aio bdevs, lvols re-appear with the same names and sizes); `test_delete_lvol_store_persistent_positive` (`:128-160`) | aio files under `$testdir` (400 MiB each) |
| Crash (`kill -9`) + reload | Only `nvmf_lvs_grow.sh dirty` among lvol tests | |

### D3. Running them in the VM

- Need root:
  - spdk_tgt needs hugepages and pagemap/PA under uio (`lib/env_dpdk/init.c:592-600`).
  - nbd needs `/dev/nbd*` and `modprobe nbd` (`autotest_common.sh:2011-2013`).
  - `autotest.sh` itself refuses non-root (`autotest.sh:27-28`).

  Run with `sudo -E`.
- Prepare hugepages first (B1/B2). The scripts never call setup.sh; autotest only exports
  `HUGEMEM=4096` (`autotest_common.sh:292-313`).
- Tools: `bash jq bc fio python3 kmod util-linux`.
  - For nvmf scripts also `nvme-cli`: `test/nvmf/common.sh:17` runs `nvme gen-hostnqn` **when
    sourced**, and fails under `set -e` if missing. Also `iproute2 iptables` for the veth/netns
    fallback (`test/nvmf/common.sh:145-230,443-472`).
  - Use `NET_TYPE=virt` to skip the physical NIC scan, and pass `--transport=tcp`, which is parsed at
    source time (`autotest_common.sh:320-337`).
- One script at a time: they share the default socket, core 0 and `/dev/nbd0..`.
- Commands:

```bash
cd $SRC
sudo -E ./test/lvol/thin_provisioning.sh
sudo -E ./test/lvol/tasting.sh
sudo -E ./test/lvol/hotremove.sh
sudo -E ./test/lvol/lvol.sh                       # everything in test/lvol
sudo -E ./test/blobstore/blobstore_grow/blobstore_grow.sh
sudo -E NET_TYPE=virt ./test/nvmf/target/nvmf_lvs_grow.sh --transport=tcp
sudo ./test/lvol/esnap/esnap                       # CUnit integration test, no hugepages
```

- Write new functional tests by copying the skeleton: source `autotest_common.sh`, start
  `spdk_tgt -m 0x1 [--wait-for-rpc]`, `waitforlisten`, use `rpc_cmd ...`, `run_test` each case,
  `killprocess`. Use `kill -9 $spdk_pid; wait $spdk_pid || true` for crash points, as in
  `nvmf_lvs_grow.sh:72-81`.

---

## E. Stock bdev modules for fault injection and test bases (26.09)

The CLI lives in `python/spdk/cli/bdev.py`. JSON parameter names come from `schema/schema.yaml`; the
C decoders are generated from it (`include/Makefile:30-33`).

### E1. Error bdev (`module/bdev/error`)

- **Create:** `rpc.py bdev_error_create <base_name> [--uuid U]` (cli `:544-552`; RPC
  `vbdev_error_rpc.c:14-41`; schema `:2597-2609`).
  - Creates bdev **`EE_<base>`** (`vbdev_error.c:538`), a bdev_part spanning the whole base, which
    claims the base (`:516-561`).
  - If the base does not exist yet, the config is kept and the part is created when the base appears
    (`-ENODEV` is treated as success, `:565-587`; `examine_config` `:685-701`). This only works if
    auto-examine allows it (B4).
  - `save_config` emits `bdev_error_create` (`:703-723`).
- **Delete:** `rpc.py bdev_error_delete EE_<base>` (cli `:554-557`; RPC `:43-74`; `vbdev_error.c:589-598`).
- **Inject:**
  `rpc.py bdev_error_inject_error EE_<base> <io_type> <error_type> [-n NUM] [-q QUEUE_DEPTH]
  [--nvme-sct SCT --nvme-sc SC] [-o CORRUPT_OFFSET -v CORRUPT_VALUE]`
  (cli `:724-750`; RPC `:76-123`; schema `:2620-2661`; options struct `vbdev_error.h:35-44`).
  - `io_type` ∈ `clear | read | write | unmap | flush | all` (schema enum `:45-58`). **There is no
    write_zeroes**, and even with `all` only READ/WRITE/UNMAP/FLUSH are ever matched
    (`vbdev_error_get_error_type`, `vbdev_error.c:203-236`). WRITE_ZEROES, RESET, COMPARE, COPY and
    others always pass through.
  - `error_type` (schema `:59-69`; behavior `vbdev_error.c:353-427`):
    - `failure`: completes `FAILED` without reaching the base, so the upper layer sees -EIO
      (`:371-373`).
    - `nvme_failure`: completes with the given NVMe SCT/SC. Non-zero `--nvme-sct`/`--nvme-sc` are
      required, and they are rejected for other types (`rpc :93-101`; `:374-377`).
    - `nomem`: completes `NOMEM`; **the bdev layer re-queues and retries it** (when other I/O completes,
      or by a 10 ms poller) (`lib/bdev/bdev.c:1741-1775`). This is effectively a delay or reorder, not
      an error.
    - `pending`: the I/O is parked in the per-channel `pending_ios` list and not forwarded (`:381-383`).
    - `corrupt_data`:
      - Reads are forwarded, then the byte at `corrupt_offset` of the returned data is XORed with
        `corrupt_value` (non-zero required, `:106-112`) (`:314-334`).
      - Writes copy the payload, XOR it, and write it with
        `spdk_bdev_write(..., buf, 0 /*offset*/, size, ...)`. **That is byte offset 0 of the base, not
        the I/O's LBA (bug, `:384-409`, especially `:398-400`).** It would overwrite LBA 0, where the
        blobstore super block lives.
      - Its completion also passes a bool as the status, so a failed write completes as `PENDING(0)`
        (`:336-351`).
      - **Do not use `corrupt_data` with `write`/`all`.**
  - `-n/--num`: number of I/Os to inject, default 1 (`rpc :80`). 0 disables. Decremented atomically
    per matched I/O (`:226-233`). `clear` sets num=0 for all types (`:148-151`) but **does not release
    already-pending I/Os**.
  - `-q/--queue-depth`: inject only while this channel's count of in-flight, forwarded I/Os is at or
    above it (`:222-224`). Pending I/Os are not counted.
  - **There is no LBA range, offset, or thread filter.** Matching is the next N I/Os of that type in
    arrival order on any channel.
- **Releasing pending I/Os:**
  - `rpc.py bdev_error_resume_pending EE_<base>` (cli `:752-757`; RPC `:125-160`; schema
    `:2662-2671`; impl `vbdev_error.c:725-781`) sets `num=0` for every vector whose type is `pending`,
    then **re-submits** each parked I/O on its own thread through the normal path. The I/O is then
    forwarded to the base and completes normally. The RPC returns before the re-submissions finish.
    All pending I/Os are released together.
  - A **reset** I/O on the error bdev **aborts** all pending I/Os with status `ABORTED` (`:168-201,363-366`).
  - **Delete and base hot-remove do not release them.** The channel destroy callback ignores
    `pending_ios` (`:499-505`), and the bdev layer asserts `io_outstanding == 0` when a bdev channel
    is destroyed (`lib/bdev/bdev.c:4350-4360`, live in `--enable-debug`). Always resume, or reset,
    before deleting or unloading anything above.
- **Doc and test status:**
  - The 26.05 CHANGELOG calls these `bdev_error_resume_io` and `error_sct`/`error_sc`
    (`CHANGELOG.md:238-243`). The code and schema use **`bdev_error_resume_pending`** and
    **`nvme_sct`/`nvme_sc`**; follow the code.
  - No upstream script uses `pending`, `resume_pending` or `corrupt_data` (grep of `test/` is empty).
  - There is no unit test for this module.
  - Existing uses: `test/bdev/blockdev.sh:484,515,769` (`all failure -n 5`; `-q` + `nomem`) and
    `test/bdev/bdev_raid.sh:895`.

### E2. Delay bdev (`module/bdev/delay`)

- **Create:** `rpc.py bdev_delay_create -b <base> -d <name> -r <avg_read_us> -t <p99_read_us>
  -w <avg_write_us> -n <p99_write_us> [-u uuid]` (cli `:499-522`; RPC `vbdev_delay_rpc.c:84`; schema
  `:2531-2565`). p99 must be ≥ avg (`vbdev_delay.c:895-899`). Docs: `doc/bdev.md:191-220`.
- **Runtime change:** `rpc.py bdev_delay_update_latency <name> {avg_read|avg_write|p99_read|p99_write} <us>`
  (cli `:531-541`; RPC `:50`; schema `:2576-2596`; impl `vbdev_delay.c:642-676`). It affects I/Os whose
  base completion happens after the update; already-queued completions keep their tick.
- **Delete:** `rpc.py bdev_delay_delete <name>` (RPC `:117`).
- **Semantics:**
  - The I/O is forwarded to the base immediately. The delay is added **after** the base completes:
    `completion_tick = now + latency` in `_delay_complete_io` (`:189-230`). The data is already on the
    base while the ack is delayed, so this models a slow ack, not an in-flight write.
  - Only READ, WRITE and ZCOPY are delayed (`:411-424,453-468`). WRITE_ZEROES, UNMAP and FLUSH keep
    type NONE and complete without delay (`:425-441,225-228`).
  - p99 applies randomly to 1 in 100 I/Os (`:403`).
  - Reset aborts delayed I/Os (`:340-350,443-449`); abort is supported (`:450-452`).
  - Supported I/O types = the base's (`:487-491`).

### E3. Malloc bdev (`module/bdev/malloc`)

- `rpc.py bdev_malloc_create <total_MB> <block_size> [-b name] [-u uuid] [-p phys_block_size]
  [-o optimal_io_boundary] [-m md_size ...]` (cli `:185-221`; RPC `bdev_malloc_rpc.c:64`; schema
  `:1685-1749`); `rpc.py bdev_malloc_delete <name>` (RPC `:98`).
- Memory comes from `spdk_zmalloc` (hugepages, or the `-s` pool with `--no-huge`), zero-filled at
  create (`bdev_malloc.c:926`). **Nothing persists** after process exit.
- **Unmap zeroes** and **write_zeroes zeroes**: both go through `bdev_malloc_unmap()`, an accel fill
  with 0 (`:520-532,613-622`). Write_zeroes is native.
- FLUSH is a no-op success (`:609-611`). It also supports COMPARE, COPY, ZCOPY and ABORT (`:670-685`).
  It advertises `write_cache = 1` (`:957`).

### E4. AIO bdev (`module/bdev/aio`)

- `rpc.py bdev_aio_create <file|/dev/X> <name> [block_size] [-r] [--fallocate] [-u uuid] [--no-wait]`
  (cli `:295-317`; RPC `bdev_aio_rpc.c:61`; schema `:1825-1853`).
  `rpc.py bdev_aio_rescan <name>` after `truncate` (`:89`). `rpc.py bdev_aio_delete <name>` (`:122`).
- Opens with **`O_DIRECT`** and silently falls back to buffered I/O if that open fails
  (`bdev_aio.c:166-183`).
- **UNMAP and WRITE_ZEROES are supported only with `--fallocate`** (`io_type_supported` `:778-795`):
  UNMAP = `fallocate(PUNCH_HOLE|KEEP_SIZE)`, WRITE_ZEROES = `fallocate(ZERO_RANGE)`. These are
  synchronous syscalls on the reactor thread (`:321-358`); the schema says "intended only for testing
  purposes". On regular files both read back as zeros. On block devices the result depends on the
  kernel's blkdev fallocate support **(verify)**. Without `--fallocate` the bdev reports neither type.
- FLUSH = synchronous `fsync()` (`:308-318`). `write_cache = 1` (`:1049`). `RWF_NOWAIT` only with
  `--no-wait` on block devices (`:187-201`; `CHANGELOG.md:507-510`).

### E5. Null bdev (`module/bdev/null`)

- `rpc.py bdev_null_create <name> <total_MB> <block_size> [-p phys] [...]` (cli `:233-287`; RPC
  `bdev_null_rpc.c:65`); `bdev_null_delete <name>` (`:102`); `bdev_null_resize <name> <new_MB>` (`:129`).
- Writes are discarded. Reads return a shared zeroed buffer **only if the caller passed no buffer**;
  a caller-supplied buffer is left untouched (`bdev_null.c:121-149`). WRITE_ZEROES is a no-op success.
  UNMAP and FLUSH are unsupported and fail (`:169-203`).
- **Not usable as a blobstore base.** It is only a performance sink, or a base for a delay bdev.

### E6. Passthru bdev (`module/bdev/passthru`)

- `rpc.py bdev_passthru_create -b <base> -p <name> [-u uuid]` (cli `:588-598`; RPC
  `vbdev_passthru_rpc.c:47`; schema `:2824-2851`); `rpc.py bdev_passthru_delete <name>` (`:80`).
- Forwards every I/O type the base supports (`vbdev_passthru.c:287-340,365-370`). Per the schema it
  is "an example and a starting point in development of new bdev type", which makes it the right
  template for a custom fault vbdev (LBA-selective hold, write-back cache emulation) if `bdev_error`
  is not enough.

### E7. Also available

`accel_error_inject_error` (`module/accel/error/accel_error_rpc.c:41`; schema `:1178-...`: opcode,
type, count, interval, errcode) injects accel-framework failures, for example in malloc's fill/copy path.

### E8. Stacking and examine order (matters for restart and tasting tests)

- `bdev_examine` runs every module's `examine_config` first, then `examine_disk`. If the bdev is
  already v1-claimed, only the claiming module gets `examine_disk` (`lib/bdev/bdev.c:732-790`).
- The error module claims the base inside `examine_config`, so the lvol module tastes `EE_<base>`
  instead of the base.
- If the base registers **before** `bdev_error_create`, lvol's asynchronous `examine_disk` may claim
  the base first, and then the error create fails.
- To stack base → error → lvol across restarts, choose one:
  - register `bdev_error_create <base>` before the base exists (also the order `save_config` produces),
    or
  - use `--wait-for-rpc` + `--no-auto-examine`, then create base and error, then
    `bdev_examine -b EE_<base>`.

---

## F. NVMe-oF/TCP loopback inside one VM, bdevperf, perf, fio

### F1. Export a bdev (target process)

```bash
cd $SRC
sudo build/bin/spdk_tgt -m 0x1 -r /var/tmp/tgt.sock &          # nvmf_tgt also works
R="scripts/rpc.py -s /var/tmp/tgt.sock"
$R bdev_aio_create /data/base.img aio0 4096 --fallocate        # or bdev_malloc_create -b Malloc0 256 4096
$R bdev_lvol_create_lvstore aio0 lvs0 -c 4194304 --clear-method unmap
$R bdev_lvol_create -l lvs0 -t lv0 1024                        # thin, 1 GiB; prints the lvol UUID
$R nvmf_create_transport -t TCP                                # tests add -o (= disable C2H success opt)
$R nvmf_create_subsystem nqn.2016-06.io.spdk:cnode1 -a -s SPDK00000000000001
$R nvmf_subsystem_add_ns nqn.2016-06.io.spdk:cnode1 lvs0/lv0
$R nvmf_subsystem_add_listener nqn.2016-06.io.spdk:cnode1 -t tcp -a 127.0.0.1 -s 4420 -f ipv4
$R nvmf_get_subsystems
```

CLI references:
- `nvmf_create_transport`: `python/spdk/cli/nvmf.py:88-148` (`-o/--c2h-success` at `:112-113`).
- `nvmf_create_subsystem` (`nqn`, `-a` allow any host, `-s` serial, ...): `:170-190`.
- `nvmf_subsystem_add_listener` (`-t -a -s -f`): `:210-227`.
- `nvmf_subsystem_add_ns` (`nqn bdev_name [-n nsid] ...`): `:313-325`.

The upstream sequence is the same: `test/nvmf/target/nvmf_lvs_grow.sh:41-44`.

### F2. Attach from a second SPDK process (SPDK initiator)

```bash
sudo build/examples/bdevperf -m 0x2 -r /var/tmp/bdevperf.sock --no-pci -z -q 32 -o 4096 -w randwrite -t 30 &
scripts/rpc.py -s /var/tmp/bdevperf.sock bdev_nvme_attach_controller -b Nvme0 -t tcp -a 127.0.0.1 -s 4420 \
        -f ipv4 -n nqn.2016-06.io.spdk:cnode1          # creates bdev Nvme0n1
examples/bdev/bdevperf/bdevperf.py -s /var/tmp/bdevperf.sock -t 600 perform_tests   # -t here is the RPC timeout
```

- `bdev_nvme_attach_controller` flags: `-b -t -a -f -s -n -q hostnqn ...` (`python/spdk/cli/bdev_nvme.py:160-226`).
- The same pattern is used upstream (`nvmf_lvs_grow.sh:47-56`).
- `bdevperf.py` options:
  - `perform_tests -q -o -t -M -w` override the command line (`bdevperf.py:27-39,66-78`).
  - The top-level `-t` is the RPC timeout, default 60 s (`:50-52`). Raise it for runs longer than 60 s.

### F3. Kernel initiator (nvme-cli)

```bash
sudo modprobe nvme-tcp                                          # cf. test/nvmf/common.sh:507
sudo nvme connect -t tcp -a 127.0.0.1 -s 4420 -n nqn.2016-06.io.spdk:cnode1
sudo nvme list                                                  # /dev/nvmeXnY, model "SPDK bdev Controller"
sudo nvme disconnect -n nqn.2016-06.io.spdk:cnode1
```

The test framework adds `--hostnqn/--hostid` from `nvme gen-hostnqn` (`test/nvmf/common.sh:17-20,540-545`).
They are not needed with `-a` (allow any host).

### F4. bdevperf usage

`build/examples/bdevperf` (`examples/bdev/bdevperf/bdevperf.c:2911-2941`, `doc/bdevperf.md`):
- `-q depth -o size -w {read,write,randread,randwrite,rw,randrw,verify,reset,unmap,flush,write_zeroes}`
  (`:28`).
- `-t sec`, `-M rwmix`, `-T bdev`, `-S period`, `-f` (continue after failures), `-U` (unique data per
  write), `-D` (random map), `-j jobfile`, `-l` (latency histogram), `-z` (wait for `perform_tests`
  RPC), `-C`.
- Plus all generic app options: `-m -r -c/--json -s --no-pci --no-huge -L ...`.
- Without `-z` the parameters are mandatory (`:2955-2985,3085-3091`).
- `-w verify` writes and reads back a pattern within one run. Useful after restarts too, but it only
  checks its own writes.

### F5. JSON config instead of RPCs (`-c file.json`)

```json
{ "subsystems": [ { "subsystem": "bdev", "config": [
  { "method": "bdev_nvme_attach_controller",
    "params": { "name": "Nvme0", "trtype": "tcp", "adrfam": "ipv4", "traddr": "127.0.0.1",
                "trsvcid": "4420", "subnqn": "nqn.2016-06.io.spdk:cnode1" } },
  { "method": "bdev_wait_for_examine" } ] } ] }
```

Run with `sudo build/examples/bdevperf -m 0x2 --no-pci -c nvmeof.json -q 32 -o 4096 -w verify -t 30`.
Parameter names are in `schema/schema.yaml` (attach controller: name, trtype, traddr, adrfam, trsvcid,
subnqn, ...). The exact JSON for any live setup comes from `rpc.py save_config`. The same file format
is used by the fio plugin (`app/fio/bdev/bdev.json`).

### F6. `spdk_nvme_perf` (raw NVMe initiator, no bdev layer)

`sudo build/bin/spdk_nvme_perf -q 64 -o 4096 -w randwrite -t 30 -c 0x4 -r 'trtype:TCP adrfam:IPv4
traddr:127.0.0.1 trsvcid:4420 subnqn:nqn.2016-06.io.spdk:cnode1'` (`app/spdk_nvme_perf/perf.c:1940-1960`).
It uses `-c` for the core mask and `-s/--hugemem-size` for memory, and supports `--no-huge` (`:1978,1993,2012`).

### F7. fio bdev plugin (optional)

- Build: clone and build fio, then `./configure --with-fio=/path/to/fio ...` (`app/fio/bdev/README.md:5-45`;
  `configure:612-620`). This produces `build/fio/spdk_bdev` (`mk/spdk.fio.mk:10`).
- Run: `LD_PRELOAD=$SRC/build/fio/spdk_bdev /path/to/fio/fio job.fio`. The job needs
  `ioengine=spdk_bdev`, `spdk_json_conf=<bdev.json>`, `thread=1`, and `filename=<bdev name>`
  (`app/fio/bdev/README.md:55-90`, `example_config.fio`).
- Use the fio binary from the same source tree. In ASAN builds, preload libasan first, as
  `fio_plugin()` does (`test/common/autotest_common.sh:1567-1593`).
- It is simpler to use the kernel initiator (F3) plus stock fio against `/dev/nvmeXnY`, or
  `test/lvol`-style nbd + fio.

---

## Appendix: items to verify once the VM exists

1. The apt names in 0.2 exist on 26.04 (the `ubuntu:26.04` image itself is already pulled): `libncurses-dev`,
   `libaio1t64`, `libssl3t64`, `libcunit1`/`libcunit1-dev` with `CU_VERSION "2.1-3"`, `libasan8`.
2. DPDK 25.11 builds with `--target-arch=x86-64-v3` (or use host-passthrough with `native`). Check
   with `grep -o 'march=[^ ]*' dpdk/build-tmp/build.ninja | sort -u`.
3. `ldd` of spdk_tgt, bdevperf and blob_ut in the VM shows no missing libraries.
4. `modinfo nbd uio_pci_generic nvme_tcp` in the VM. On generic kernels these are in base `linux-modules`.
5. `sudo PCI_ALLOWED=none DRIVER_OVERRIDE=none HUGEMEM=4096 scripts/setup.sh` leaves virtio
   devices bound to `virtio-pci` (`setup.sh status`).
6. Smoke test: `test/unit/lib/blob/blob.c/blob_ut -s blob_bs_nocopy_extent -t blob_thin_prov_rw`,
   then `sudo -E ./test/lvol/thin_provisioning.sh`.
