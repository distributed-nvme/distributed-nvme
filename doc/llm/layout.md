# layout.md — Repository Layout

This document owns the layout of the repository: the module identity, the
directory tree with the role of every Go package directory, how the
integration suites are run, where the documents for people and for the
LLM live and who may name whom, the dependency rules between the packages,
protobuf generation, and the rules every binary's `main` follows, so that
the documents and the imports agree on every package path. It leans on
`dependencies.md` for the module's direct dependencies, on `architecture.md`
for the system the packages implement, and on the component documents for
what each package holds and which of its files holds what.

## Module identity

The repository, https://github.com/distributed-nvme/distributed-nvme, is one
Go module, and the repository root is the module root. `go.mod` declares the
module path `github.com/distributed-nvme/distributed-nvme`, the prefix of
every internal import string. `go.mod` also pins the Go version and is
authoritative for it: the code relies on standard-library features that
version provides (`log.md`, Placement; `osclient.md`, Scope and placement).
The direct dependencies, and why each is allowed, are `dependencies.md`,
Direct dependencies.

Library packages sit directly under the module root, with no "pkg/" or
"internal/" prefix, so the file paths the component documents use —
`common/log.go`, `common/osclient.go`, `common/interceptor.go` — are literal
repository paths. Binaries live one per directory under `cmd/`.

## Directory tree

The table names every Go package directory of the repository by its path,
with its role, and the other entries that matter. A package directory that
arrives, leaves or moves changes the table in the same commit.

Package boundaries are binding; the split of a package into files is not:
implementers MAY split a package's files differently but MUST keep the
package boundaries. Which file holds what is the package's own concern, and a
component document names its package's files where its reader needs them.
Unit tests are colocated `_test.go` files inside each package.

| path | role |
|---|---|
| `go.mod`, `go.sum` | the module (Module identity) and its requirements (`dependencies.md`, Direct dependencies) |
| `Makefile` | the build entry points: protobuf generation and formatting (Protobuf generation), the binaries (`cmd/` wiring), vet and test over the whole module, the packages with files of the build tag `dnvtest`, and those with a file that imports the fake `dnv_tgt` (`integtest/tgtfake`), whose build the tag changes, tested a second time with the tag, the short tests of the whole module under the race detector, which needs cgo and a C compiler, at a parallelism a machine of less memory lowers, which the hosted CI does not run, since its job that runs the tests installs no C compiler, the fetch of the etcd release the integration suites pin (`dnv-worker.md` EU7); the data plane's targets, each one goal of `dataplane/`'s own Makefile, which builds `dnv_tgt` against the SPDK trees its bootstrap makes (`dataplane.md` DP9): `dataplane`, its default goal, both builds and the unit tests, `dataplane-product`, the product build, `dataplane-release`, the product build of the release variant, the one the release ships, `dataplane-unit`, the run of the unit tests, `dataplane-check`, the static checks, and `dataplane-stage`, the stage of the data plane's runs on the lane; and the release target, which builds the six Go programs for Linux x64, static, stripped and free of build paths, from a tagged and clean checkout into one archive with the `dnv_tgt` that `DNV_TGT` names, the product build of the release variant at its path by default, `LICENSE`, `dataplane/THIRD_PARTY_NOTICES`, the license notices of the code linked statically into `dnv_tgt` (`dataplane.md` DP9), copied as it is, since a release build has no SPDK tree, and `deploy/`, whose CSI manifests it gives the image tag of the release's version, beside a file with the archive's checksum, under `_out/` or the folder `RELEASE_OUT` names; before it builds anything, it refuses, through `scripts/check_release_tgt.sh`, a `DNV_TGT` that is missing, saying how to build it, no x86-64 program, the test build or no `dnv_tgt` at all, one that names a folder to look for its libraries in, or one that needs a runtime library outside `DNV_TGT_LIBS`, the list a node installs (`architecture.md`, Components: invocation reference), and one whose version, which `dataplane/`'s build links in from `git describe --tags --always --dirty` of its tree and `dnv_tgt_get_info` answers, is not the tree's, so that no `dnv_tgt` of another commit, or of this one before its tag, ships beside this commit's programs, or one built from a tree with changes to tracked files, unless `VERSION` is given on the command line; the target builds no `dnv_tgt`, which goes in as it was linked once, with its symbols and the paths of the SPDK tree it was built against, so that every release build of a commit takes the same file; the version is the tag on the commit, which Go takes from the nearest directory, at or above the tree, whose `.git` is a directory: a checkout stamps its own commit, and the target refuses a tree whose `.git` is not a directory, as a git worktree's, a submodule's or an unpacked source archive's, since its binaries would carry the commit of another checkout, or none; the archive is reproducible on the same commit with the same history and tags, the same Go and Go settings, tar and gzip, the same `DNV_TGT` file, no file git ignores under `deploy/`, and any umask that leaves the owner every right |
| `.github/` | the hosted CI, `.github/workflows/ci.yml`, in three jobs: one runs vet, the gofmt check, `bash -n` on every shell script, the doc lint and `make test` with the etcd `make fetch-etcd` fetches, then the Python unit tests of the data plane's lab and performance kit, once the lab's message classes are generated, with no SPDK; a second bootstraps the pinned SPDK in its debug build with the sanitizers, builds the data plane, and runs its unit test programs and its static checks; a third bootstraps SPDK's release build, links the product `dnv_tgt` once, builds the release twice with that one file, in the checkout and in a whole copy of it with a Go build cache of its own, and fails when the two checksums differ; all three run in the Ubuntu release the lane runs, from a clone with the whole history and its tags |
| `scripts/` | the scripts of the root `Makefile`'s targets: `scripts/check_release_tgt.sh`, the release's check of the `dnv_tgt` it ships, its build and its version among it, which reads the file and never runs it, since an SPDK program runs only on a node or on the lane (`dataplane.md` DP26) |
| `doc/human/` | the human docs (Human docs and LLM docs): `introduction.md`, what dnv is for, its programs, its make-up and its behaviour with diagrams, its requirements, the status of the release and how to get it; `core_glossary.md`, the core words of dnv in plain language; `scope.md`, what dnv promises, the data loss it accepts, what it does not do and every known limit of dnv beyond the test suites and the enforced sizes, with its state; `operations.md`, the procedures an operator follows by hand, each with its symptom, its check, what dnv does alone, the safe steps, the steps that can lose data, when to stop and the test that checked it, or that none did, opening with a list of its sections by subject: the read of what is wrong across a cluster, which comes first, the forced-start guide, which comes next, and the procedures for nodes, the networks, pools, volumes, the control plane, Kubernetes and hosts; and the two tutorials, user guides that run the system on one machine with every command complete: dnv alone, with a host connected over nvme-stas, and dnv under a one-node Kubernetes through the CSI driver |
| `doc/llm/` | the LLM docs (Human docs and LLM docs), the design documents the code follows: `README.md`, the entry point, with what each document owns, the suites and the rules for docs and code comments; `architecture.md` for the system as a whole; one document per component and per shared piece; the repository-level documents (this one and `dependencies.md`); the documents of the end-to-end suite and the tutorial suite; and `glossary.md`, the project vocabulary |
| `bin/`, `_out/`, `integtest/bin/` | build outputs, never committed: the binaries of `cmd/` in `bin/`, the release archive, its checksum file and the folder it is made from in `_out/`, and in `integtest/bin/` the built drivers, the etcd download cache the suites and the unit tests share, safe for fetches started at once (`dnv-worker.md` EU7), the k3s binary and the archives of the driver's sidecar images the csi suite keeps in the same cache, which the tutorial suite reads too (`csi.md` CSI1), the gojq fallback a suite installs when the machine running it has no jq, csi-sanity, which the csi suite builds, the logs a suite of the lane fetches at its end, one folder for each run under `integtest/bin/lane/`, and the runner's output, one directory for each time it runs |
| `pb/` | package `pb`: the protobuf schema `pb/schema.proto` and the Go code generated from it, committed (Protobuf generation), beside tests that read the schema's descriptors, among them the freeze test, which holds the schema to the layout of each release that `pb/testdata/` holds (Protobuf generation) |
| `common/` | the shared leaf package: the constants, with the bounds and defaults of a pool's conf and the timer rule of its lease (`architecture.md`, Common validation; `dataplane.md` DP23); the name formats of the objects dnv makes in `dnv_tgt`, of its NQNs and of the agents' local-store files, with their strict parsers and the deterministic UUIDs and identities (`dataplane.md` DP21; `architecture.md`, Agent local-store paths); the pure geometry of a mirror's legs and a slice's store, which the gateway, the worker and the CSI driver share (`architecture.md`, Allocation); the name format of a worker's repair with its reserved prefix (`architecture.md`, Common validation); the cut of a text to the row text cap the agents and the gateway share (`architecture.md`, Live-state reporting), the build version every program prints for `--version` and every daemon logs at its start (`architecture.md`, Components: invocation reference), logging (`log.md`), the OS client and its fake (`osclient.md`), and the gRPC interceptors, the message-limit options and the keepalive options (`grpc.md`) |
| `etcdutil/` | the one door to etcd: typed reads, writes, scans and watches and the STM runners over one client, with the protobuf (un)marshaling and the etcd log records inside (`dnv-worker.md`, EU1 to EU7) |
| `model/` | the etcd data model as Go, shared by the gateway, the worker and dnv-cdc: key formats and their parsers, the `cluster_id` derivation, the typed SP snapshot loader, capacity-key maintenance, the geometry of a pool from its stored conf, the space answers of the gateway's capacity read and per-pool read, the allocator's candidate scans, the mutations the gateway and the worker share, the grow and repair-wait rules the worker and the gateway's status read share, and the worker's sp-drain and clone-drain steps (`dnv-worker.md`, MD1 to MD9) |
| `gateway/` | dnv-gateway, the stateless server of the `Gateway` gRPC service: serving and the trace-id mint, the shared handler helpers, the handlers in one file per resource group, allocation and request validation (`gateway.md`) |
| `worker/` | dnv-worker: the vote worker, the shard workers, the per-object revision workers with their dn, cn and sp roles, the agent-connection cache, the `ClusterConf` cache, health bookkeeping, the bitmap pushes, the automatic reactions and the sp and clone drains (`dnv-worker.md`) |
| `agent/` | the mechanism both agent roles share: bootstrap and the startup state, the local store with its row, probe and test, the revision gate, the stored-conf validators, the lock hierarchy, `ResInfo` tracking, the clone bitmap-chunk store, the part of teardown by sweep both roles share, the store of each object's latest observation with the bookkeeping of its background read, the converge marks, the host name both size calls report, the check of the node's `dnv_tgt` of the agent's role, and the bounded command, listing and disk-size calls of a package that touches the node (`dnagent.md`, Shared mechanism — package `agent`) |
| `agent/dnagent/` | the dn role, the `DiskNodeAgent` service (`dnagent.md`, The dn role — package `dnagent`) |
| `agent/cnagent/` | the cn role, the `ControllerNodeAgent` service (`cnagent.md`) |
| `agent/nodecheck/` | the node check and the gather of `dnv-agent`: the node check of a role, which reads back the node's preparation, the settings files of the role's `dnv_tgt` and the running process; and one archive for a bug report of a node's versions, its memory and `dnv_tgt` settings, its kernel log, the dumps of its `dnv_tgt` processes, the agent's log and the processes' journals, and the local-store listing; never a server (`dnagent.md` CM5, CM6) |
| `agent/tgt/` | the JSON-RPC client of `dnv_tgt`, the SPDK process of a node's data plane, which every Go caller of it shares: the pool of connections over its Unix socket, the timeouts by class of call, the error classes the agents tell apart, one log record per call, and a typed method for each RPC the agents, their test hooks and the conformance scripts call, with the RPC names as constants (`dataplane.md`, The client) |
| `cdc/` | dnv-cdc: the etcd watcher of the `CdcEntry` keys, the per-host view registry, the discovery-log rendering and the NVMe/TCP discovery controller (`cdc.md`) |
| `ctl/` | dnvctl: the cobra command tree, one file per noun group, and in `ctl/root.go` what the groups share — the viper binding, the dial, the result rendering and the exit codes (`dnvctl.md`) |
| `csi/` | dnv-csi: the Container Storage Interface driver, served over a unix socket to Kubernetes: the identity service; the controller plugin, which is a gRPC client of the gateway, with the volume naming and the conversion of the gateway's capacity answer to the volume model; and the node plugin, with the follower, the node's NVMe connects, the mounts and the kernel's event socket (`csi.md`) |
| `integtest/` | the integration suites, one shell script per suite, but the end-to-end suite, whose driver `integtest/e2e_test.sh` sources its parts under `integtest/e2e/`, never run alone: the helpers its cases share, its setup with the ending every case shares, and one file for each case; the runner `integtest/runner.sh` with its configuration file, `integtest/runner-lane.conf`, which runs the Go-driven suites on the lane, the conformance suite, the agent smokes and the node check's lane test among them (The runner); the script that fetches the etcd release the suites pin, `integtest/fetch_etcd.sh`, the script that counts, in worker logs copied out of a run, the worker's failed check rounds by cause, the check streams it failed to open or to send a round on, its health changes to unreachable and its late observations, `integtest/round_counts.sh`, which only the e2e suite's many-pools case runs, to log the rounds of its build, the tutorial suite `integtest/tutorial_test.sh`, which runs the two tutorials from a release archive on the lane (`tutorial_integtest.md`), the Go side's lane harness `integtest/lanelib.sh`, which a suite that starts `dnv_tgt` on the lane sources, never runs, for the stage, the lane's lock, the hugepage pool, the processes and the check for residue (`dataplane.md`, The lane harness), the suites' lane mode `integtest/lanesuite.sh`, built on it and sourced the same way, for the roles of a suite as processes on the lane, their faults, the teardown and the residue and crash checks (The lane mode), the lane smokes of the two agent roles, `integtest/dn_smoke.sh` and `integtest/cn_smoke.sh`, and the node check's lane test `integtest/nodecheck_lane.sh` (`dnagent.md` and `cnagent.md`, Integration test plan), and the flake record `integtest/flakes.txt`, one line for each test that fails now and then, with when it was first and last seen, how to run it alone and its cause, a text file so that it may carry dates, beside the suites' drivers and fakes (below) |
| `integtest/dnagentctl/` | the gRPC driver of one dn agent, for checks of the dn role on the lane and by hand |
| `integtest/cnagentctl/` | the gRPC driver of one cn agent, for checks of the cn role on the lane and by hand |
| `integtest/agentfake/` | the fake dn and cn agent as a library: the agents' gates, the `*Info` derived from each object's last accepted request, the levers and the format of the behavior file that sets them, the stored state in memory or in a state file, and the fleet that serves fake agents inside a Go test's process over in-memory connections, one per address and port (`dnv-worker.md`, Integration test plan) |
| `integtest/fakeagent/` | the program over `integtest/agentfake` that serves one fake dn or cn agent over TCP, its levers read from a behavior file, which the worker and gateway suites run in place of real agents |
| `integtest/workerctl/` | the etcd driver that plays the gateway in the worker suite, a front over the planting library that adds the reads a shell suite needs and runs the `model` operations of an operator's repair as the gateway does; the gateway suite reads etcd back through it and plays the worker through it; the cdc, end-to-end and csi suites run it only as a constants printer |
| `integtest/plant/` | the planting library: the writes that plant a desired state into etcd as Go calls, through `model` and `etcdutil` as a gateway's STM would and with the placement the caller chooses; `workerctl` is a front over it, and the worker's Go tests may call it |
| `integtest/cdcctl/` | the etcd driver that plays the gateway and the worker for the `CdcEntry` keys in the cdc suite |
| `integtest/gatewayctl/` | the gRPC driver of the gateway suite, one subcommand per `Gateway` RPC |
| `integtest/fakegateway/` | every `Gateway` method behind a behavior file, which the dnvctl suite runs in place of a gateway |
| `integtest/tgtfake/` | the fake `dnv_tgt` as a library: a stateful, in-memory model of one `dnv_tgt` of one role and one build, served over a Unix socket in the test's folder so that `agent/tgt` runs against it unchanged, with the node's media that outlive its instances, the network that links the fakes of one test, and the test's view of the calls, its faults and its levers; the agents' unit tests and the conformance suite's tests run against it (`dataplane.md`, The fake dnv_tgt) |
| `integtest/tgtconform/` | the conformance suite of `dnv_tgt`: the program that runs the JSON scripts under `integtest/tgtconform/scripts/`, which it embeds, against a DN-role and a CN-role `dnv_tgt` through `agent/tgt`; its tests, which run every script against `integtest/tgtfake` and hold the scripts to every method and refusal the agents rely on; `integtest/tgtconform/run_lane.sh`, which runs the program on the lane against the product and the test build; and `integtest/tgtconform/restart_lane.sh`, which the program runs on the lane for a script's restart step, to end a process by a kill or by SIGTERM, remove what it leaves and start it again as `integtest/tgtconform/run_lane.sh` started it (`dataplane.md`, Conformance suite) |
| `cmd/dnv-gateway/` | the `main` of `dnv-gateway`, the control-plane API server |
| `cmd/dnv-worker/` | the `main` of `dnv-worker`, the control-plane worker |
| `cmd/dnv-agent/` | the `main` of `dnv-agent`, the node agent in its dn and cn roles, with the node check and the gather |
| `cmd/dnv-cdc/` | the `main` of `dnv-cdc`, the central discovery controller |
| `cmd/dnvctl/` | the `main` of `dnvctl`, the operator CLI |
| `cmd/dnv-csi/` | the `main` of `dnv-csi`, the CSI driver |
| `deploy/` | the deployment files: the install kit (`architecture.md`, Components: invocation reference), which enables no unit: under `deploy/modules-load.d/` the kernel module list of a host, which a boot loads, under `deploy/systemd/` the systemd units of the agents, the gateway, the worker and the cdc, with an example unit for etcd and a unit that loads at boot the operator's copy of the firewall example, `/etc/dnv/dnv-filter.nft`, the template unit of `dnv_tgt`, one instance for each role of a machine, and the unit of the node preparation each instance pulls in, and under `deploy/dnv/` the config examples of those daemons and of `dnvctl`, the start-up config and the settings file of each role's `dnv_tgt`, and the node preparation's script and its settings (`dataplane.md`, Units, start-up configs and node preparation); under `deploy/nftables/` the example firewall table that keeps the hosts off every port of dnv but the controller nodes' NVMe/TCP ports and the cdc's (`architecture.md` [D19]); and the CSI driver's container image recipe, the plain manifests that deploy its two plugins with the Kubernetes sidecars, and an example network policy that keeps other pods off dnv (`csi.md`, Deployment, CSI20) |
| `dataplane/` | the SPDK data plane: the blobstore fork, the dnv bdev modules, the dnv_tgt program that links them with SPDK, the lab and the perf kit, and `THIRD_PARTY_NOTICES`, the notices of the code `dnv_tgt` links statically, which the release copies into its archive and the folder's static checks hold to its SPDK tree; a folder with its own Makefile, scripts, tests and documents under the rules of `dataplane/README.md`, which holds no Go file and which `doclint` does not walk |
| `doclint/` | a test-only package: the lint that holds the documents under `doc/` and `README.md` to the documentation rules, the placement and reference rules among them (Human docs and LLM docs) |

The integration suites are driven over ssh. The worker, gateway and dnvctl
suites need no root: each runs on one server as a plain user, its processes
bound to an address the run gives apart from its ssh destination. Every
suite that starts `dnv_tgt` runs on the lane alone, the one test machine
SPDK programs run on, through `integtest/lanelib.sh`, as root there for
what needs it, and never on the machine that builds (`dataplane.md` DP26):
the cdc, end-to-end, Kubernetes and tutorial suites in the lane mode (The
lane mode), and the conformance suite, the lane smokes of the two agent
roles and the node check's lane test on the harness itself. The drivers and
fakes are test drivers only, never linked into a `cmd/` binary. The
end-to-end suite adds no driver of its own and drives the shipped `dnvctl`
for every control-plane call (`e2e_integtest.md` E2E2). One dnv suite runs
at a time: on the lane the suites share one kernel, one loopback, one
hugepage pool and one set of cores, and the lane is held by a lock the lane
harness and the data plane's own suites share; nothing enforces the rule
for the suites of a plain user, which the runner runs one after another.
What each suite
proves is its document's: `e2e_integtest.md`, `tutorial_integtest.md`,
the Integration test plan
of `dnv-worker.md`,
`cdc.md`, `gateway.md`, `dnvctl.md`, `csi.md`, `dnagent.md` and
`cnagent.md`, and the Conformance suite of `dataplane.md`.

**The lane mode.** `integtest/lanesuite.sh`, which a suite that starts
`dnv_tgt` sources, never runs, on top of `integtest/lanelib.sh`, makes every
role of the suite, the control plane, each controller node, each disk-node
machine and each host, a set of processes on the lane. A role has a loopback
address of its own, 127.0.0.x, which its processes bind and the records
name, apart from the ssh destination, whose name need not resolve on the
lane; ports of its own on that address; a work folder of its own; and a
process group, its launcher's, which starts every process of the role, so
that one signal to the group is the reset of a machine. A node role runs one
`dnv_tgt` of its kind, as a machine runs one for each role
(`dataplane.md`, Process model): a controller node's beside its cn agent,
and a disk-node machine's shared by several dn agents on image files; a host
role is the lane's kernel NVMe/TCP host, or an SPDK host process, a test
build with the host's start-up config, driven by its JSON-RPC calls. A
controller node's cn agent starts with the role's address as its leg source
address, so that its leg and clone-source connections leave from that
address (`architecture.md` [D19]), as the hosts' attached connections leave
from theirs, and a drop
by the role's address reaches them; the control plane's dials and an SPDK
host's discovery leave from the loopback's own address. Each
`dnv_tgt` has a core mask disjoint from every other's and a memory size of
its own. The kernel host is the build host's kernel too: a suite's kernel
controllers are those of its own host NQNs, by which its cleanup and the
runner's check find them, and no suite disconnects every controller, unloads
or loads a module back, or shapes traffic with `tc` on the shared loopback;
the deploy of the data plane's stage and the release's clean leave the
kernel's NVMe controllers alone (`vm-run.sh --keep-kernel-hosts`).
Every process a suite starts carries the suite's mark in its environment,
by which the sweep at a run's start, the teardown at its end and the residue
checks find the suite's processes and no other, and a process is signalled
by its pid file and its start time, never by a pattern. A fault is a process
signal, the group's for a machine; a drop by address and port in the
suite's own nftables table, among them the cut of one address from several
listeners, whose two rules, the packets from the address to the listeners
and those back, go in in one transaction, so that the address loses every
listener at one instant and nothing else, and count the packets they drop,
which a case reads to tell a cut that met its traffic from one that matched
nothing; an error or delay bdev made and driven through the test build's
RPCs; or a listener's removal. Every run, passed or
failed, leaves the lane as it found it: the suite's diagnostics first, while
everything runs, then every program stopped, each `dnv_tgt` held to a clean
stop, its exit status zero and no sanitizer finding or failed assert in its
log, the suite's kernel controllers disconnected, its table deleted, the
hugepage pool given back and every log of the run fetched into a folder of
`integtest/bin/` that the run prints; a residue check that reads the RPC
listings of every `dnv_tgt` and the process list fails the run on anything
left. The crash scan of a suite in the lane mode reads Go's crash lines in
every program's log and the sanitizer and failed-assert lines in every
`dnv_tgt` log. A run that fails therefore leaves no state in place for a
developer to read: what it shows is its diagnostics and its fetched logs.

**The runner.** `integtest/runner.sh` runs the suites one after another,
never two at once, in the order its configuration file lists the runs, each
run a suite and its arguments. Its configuration, `integtest/runner-lane.conf`
unless another is named, runs the Go-driven suites on the lane. Its first
runs are the conformance suite, `integtest/tgtconform/run_lane.sh`, which
stages the two builds of `dnv_tgt` itself (`dataplane.md`, Conformance
suite), the two agent smokes and the node check's lane test, each of the
lane harness and taking the lane as its one plain argument; then the worker
suite in its two etcd modes, the gateway and dnvctl suites, each bound to
the control-plane role's address, and the cdc, end-to-end, Kubernetes and
tutorial suites in the lane mode; the end-to-end suite runs once for each
shape it is run at and once for each of its many-pools, three-leg, reboot
and upgrade cases alone. The guests come from the runner's command line,
one flag for each guest, `--cp`, `--cn`, `--dn` or `--host`, as the
end-to-end suite takes them, or `--lane`, which gives one guest that every
name of the file stands for and takes no role flag beside it; a guest is an
ssh destination, a user at a host or a host alone. The configuration file
names the guests by role and position, `{cp0}`, `{cn0}`, `{cn1}` and so on,
so the file holds no address and no login. The runner puts each guest in
where its name stands when it reads the file, and refuses, before anything
runs, a name the command line gave no guest for and a flag whose value is no
ssh destination. Each suite still stops at its first failure, and a case
dropped as a known limit leaves its suite's own case list, so that it never
stops the suite before its later cases. The
runner judges a run by the suite's exit status alone and takes the failing
stage and its trace id from the failure report every suite prints. After a
failed run, a usage error included, it keeps the run's output and runs the
same suite with the same arguments as a cleanup-only run, so that the next
run finds the guests clean; then it goes on with the next run. Before that
cleanup it copies the logs the suite left in its work directory on each of
the run's guests next to the kept output, but for a suite of the lane
harness, which fetches its logs itself and prints their folder: the runner
then copies nothing and names that folder. When the run's guests are one
machine, `--lane` given or every role flag naming one guest, the runner
looks at that machine as root once every run is over, reading only: no
`dnv_tgt`, no process that carries a suite's mark, no 2 MiB hugepage, no
nftables table of a suite, no kernel NVMe controller of a suite's or an
agent smoke's host NQN or of a subsystem whose NQN dnv mints, as the dn
smoke's legs are, and no k3s; and, against what it read there before the first run, the
kernel settings a k3s changes when it starts as they were, and no link,
iptables chain, nftables table, process or network namespace of k3s or of
podman's own networks that was not there (`csi.md` CSI1, CSI4); a machine
found not clean, or not looked at, fails the runner's exit status. The runner ends with a summary of
every run, naming the guests it was given, the failing stage of each failed
run and whether its cleanup finished, and the lane's check when it ran, and
exits non-zero when any run failed. It names the
commit the tree is on and whether the tree holds changes when it starts,
and its summary names both as read at the start and at the end, since every
suite builds the programs from the working tree; a git call that fails
reads as unknown, never as clean. An interrupted runner starts no further
copy, no cleanup-only run, no later run and no check of the lane, and stops
once the running suite or copy has ended.

## Human docs and LLM docs

Every tracked markdown file outside `dataplane/` is one of three things:
`README.md` at the repository root, a human doc under `doc/human/`, or an
LLM doc under `doc/llm/`. The markdown files of `dataplane/` follow the
rules of `dataplane/README.md` instead. A human doc is written for people, in the words of
`core_glossary.md` and ordinary Linux storage words, and it explains any
other project word in the sentence that first uses it; an LLM doc is
written for the LLM and maintainers. A human doc never links to, names or
cites an LLM doc: not by a link or an image whose target is under
`doc/llm/`, not by an LLM doc's file name, and not by a rule id. The bare
name `README.md` is the root README's as well and may be written; a path
to the LLM one may not. An LLM doc may refer to a human doc by its bare
name, and a link from an LLM doc to a human doc is a markdown link relative
to the LLM doc. The root README may say that the documents under
`doc/llm/` exist and whom they are for, naming the directory and no file in
it.

The reason: a human reads only the human docs, and the LLM reads both. A
human doc that names an LLM doc leads its reader where the words are not
theirs, since an LLM doc uses the full vocabulary of `glossary.md` and
cites rules by id; the directory name alone tells a developer that the
design documents exist.

In a human doc, another doc is a markdown link with a path relative to the
file, so that a reader on GitHub can follow it; file and program names stay
in backticks, and a backticked path of a file is written from the
repository root, where `doclint/` looks it up. No two docs share a base
name, so that a bare name names one document wherever it is cited, except
the two `README.md`, which are never cited by their headings. `doclint/`
enforces the placement, the references of the human docs, that every
markdown link of every doc names a file of the tree, and the unique base
names.

## Dependency rules

"May import" lists internal packages; anything not listed is forbidden.

| package | may import (internal) | external notes |
|---|---|---|
| `pb` | — | generated code only, its tests aside; imports the gRPC and protobuf runtimes |
| `common` | — | the standard library, `golang.org/x/sync`, protobuf and gRPC. MUST NOT import `pb`, the etcd client or viper: it stays the leaf. `PbToLogValue`, the `OsClient` and the interceptors all operate on the generic `proto.Message`; `_test.go` files in `common` MAY import `pb` for fixtures. |
| `etcdutil` | `common` | the etcd client, its `concurrency` package included, and the two modules that arrive with it (`dependencies.md`, Direct dependencies). Takes `proto.Message` parameters and MUST NOT import `pb`; its `_test.go` files MAY import `pb` for fixtures, as in `common`, because the tests of `dnv-worker.md` EU7 need a concrete `proto.Message`. |
| `model` | `common`, `pb`, `etcdutil` | the etcd data model as Go (`dnv-worker.md`, MD1 to MD9): key formats, `cluster_id`, capacity keys, the allocator, the shared mutations. No gRPC; never dials an agent; MUST NOT import `gateway`, `worker`, `agent`, `cdc` or `ctl`. |
| `gateway` | `common`, `pb`, `etcdutil`, `model` | gRPC server and client: it dials agents |
| `worker` | `common`, `pb`, `etcdutil`, `model` | gRPC client only: it dials agents (`dnv-worker.md`) |
| `agent`, `agent/dnagent`, `agent/cnagent` | `common`, `pb` and `agent/tgt`, the client of the node's `dnv_tgt`, which the mechanism's check of that process (`dnagent.md` SH36) and the two roles call; the two role packages also `agent`, the shared mechanism they build on; the `_test.go` files of all three also `integtest/tgtfake`, the fake `dnv_tgt` their unit tests run against, and those of the two role packages `integtest/agentfake`, which the tests that compare the fake with the real agents drive (`dnv-worker.md`, Integration test plan) | gRPC server only; no etcd: agents never talk to etcd (`architecture.md`, System overview) |
| `agent/nodecheck` | `common`, `agent` and `agent/tgt`; its `_test.go` files also `integtest/tgtfake`, the fake `dnv_tgt` of each role the check's and the gather's tests read | no server, and no client but the `dnv_tgt` client of `agent/tgt`: it reads the node through the `OsClient`; no etcd |
| `agent/tgt` | `common` | the standard library besides; no `pb`, no etcd, no gRPC: a JSON-RPC 2.0 client over a Unix socket, the one every Go caller of `dnv_tgt` reads its answers through (`dataplane.md`, The client) |
| `cdc` | `common`, `pb`, `etcdutil`, `model` | serves NVMe-oF discovery, not gRPC |
| `ctl` | `common`, `pb` | gRPC client of the gateway; cobra, pflag and viper, because the dnvctl command tree and its viper binding (`dnvctl.md` CT9) live here, not in `cmd/dnvctl` (`dnvctl.md`, Files); no etcd |
| `csi` | `common`, `pb` | gRPC client of the gateway, under the shared client chain, and gRPC server of the CSI services, under an interceptor of its own (`csi.md` CSI8); the CSI spec module (`dependencies.md`, Direct dependencies); no etcd |
| each `cmd/` package | the matching top-level package and `common`. `cmd/dnv-worker`, `cmd/dnv-gateway` and `cmd/dnv-cdc` also `etcdutil`: each main builds the client its `Run` takes. `cmd/dnv-agent` also `agent/nodecheck` and `pb`, for the node check, the gather and the `NvmeTrConf` it reads from a role's flags, and `agent`, `agent/dnagent`, `agent/cnagent` and `agent/tgt`, the packages a role's agent is built from (`dnagent.md` CM4); its `_test.go` files also `integtest/tgtfake`, which runs the kit's start-up configs and serves the node check and the gather in their tests. `cmd/dnvctl` imports only `common` and `ctl`, and `cmd/dnv-csi` only `common` and `csi`. | cobra and viper live here, for the flag, config and environment parsing and the subcommand trees (`architecture.md`, Components: invocation reference; `dnagent.md` CM1), except for dnvctl, whose tree is `ctl`'s and whose main imports neither |
| each `integtest/` driver | `common`, `pb`; `integtest/agentfake` for `fakeagent`; `model` and `etcdutil` for `workerctl`, which plays the gateway, and `cdcctl`, which plays the gateway and the worker for the `CdcEntry` keys; `model` for `cnagentctl`, which builds a pool's record with the control plane's defaults of a pool's conf and its slice geometry; `integtest/plant` for `workerctl`, which writes through it | test drivers only, never linked into a `cmd/` binary |
| `integtest/agentfake` | `common`, `pb`, `agent` (`CheckRoundCtx` and `Timestamp`, `dnagent.md` SH24, SH28) | a test library: imported by `fakeagent` and by the `_test.go` files of `worker`; the `_test.go` files of `agent/dnagent`, `agent/cnagent`, `gateway` and `cdc` MAY import it; no other package does, so it is never linked into a `cmd/` binary; it MUST NOT import `agent/dnagent` or `agent/cnagent`, whose tests import it; gRPC server and client, over TCP or over in-memory connections |
| `integtest/plant` | `common`, `pb`, `etcdutil`, `model` | the planting library, test code only: `workerctl` and the `_test.go` files of `worker` may import it, no other package does, and it is never linked into a `cmd/` binary |
| `integtest/tgtfake` | `common`, `agent/tgt` | a test library: `_test.go` files and `integtest/tgtconform` may import it, no other package does, so it is never linked into a `cmd/` binary; it serves JSON-RPC over a Unix socket, with no gRPC and no etcd |
| `integtest/tgtconform` | `common`, `agent/tgt`, `integtest/tgtfake` | a test program, never linked into a `cmd/` binary: it calls a real `dnv_tgt` through `agent/tgt`, and its `_test.go` files run its scripts against `integtest/tgtfake` |
| `doclint` | — | test-only; reads the documents and the sources as files |

Consequences worth stating: the agent, dnvctl and dnv-csi binaries do not
link the etcd client, and there are no import cycles because `common` and `pb` import
nothing internal. The central etcd helpers are a package of their own,
`etcdutil`, rather than part of `common`, so that the etcd client is linked
only into the binaries that use it. The pure geometry lives in `common`,
not `model`, because the CSI driver, which may not link the etcd client,
sizes a pool by the same arithmetic the gateway allocates by, and two
copies of one formula drift. `agent/tgt`
imports nothing internal but `common`, so that the agents, the fake
`dnv_tgt` and the conformance driver read every answer of `dnv_tgt` through
the one package, and the fake, which only test code imports, never ships.

## Protobuf generation

`pb/schema.proto` is dnv's one protobuf schema; `architecture.md` and the
component documents specify its messages and its three services, `Gateway`,
`DiskNodeAgent` and `ControllerNodeAgent`. It sets the `go_package` option to
the import path of `pb`, `github.com/distributed-nvme/distributed-nvme/pb`.

Do not add a proto `package` statement: the fully-qualified gRPC method names
would change from "/Gateway/…", "/DiskNodeAgent/…" and
"/ControllerNodeAgent/…" to "/<pkg>.Gateway/…", and the `method` attribute of
the interceptor records (`grpc.md`, L1), the suites that match it and any
recorded logs rely on the unqualified names.

The `gen` target of the `Makefile` regenerates `pb/schema.pb.go` and
`pb/schema_grpc.pb.go` with `protoc` and its two Go plugins, `protoc-gen-go`
and `protoc-gen-go-grpc`, which must be on the PATH. The generated files are
committed, so go build, go test and CI never require protoc; `gen` is rerun
only when `schema.proto` changes, and its output is committed with that
change. The `fmt` target formats the Go sources with gofmt and the schema
with clang-format, in the style `.clang-format` pins; run it before committing
a proto change.

**Release layouts.** `pb/testdata/<tag>/` holds the layout of a release's
schema, `schema.binpb`, the file descriptor of its schema as its generated
code embeds it, made once by that release's own code in a copy of its tag
and never refreshed. The freeze test of `pb` holds the schema to every
release's layout there, so the schema keeps the rules of
`architecture.md`, Upgrade in lockstep; with no release layout there it has
no release to keep, and it skips. Its check of the comparison itself runs
on a copy of the current schema's layout, with a case for each change it
must catch. Once a release is tagged, its directory joins `pb/testdata/`.
Reason: protobuf decodes a renumbered, retyped or removed field with no
error, so only a comparison with what a release wrote shows the break, and a
layout regenerated from today's schema would agree with any change.

## `cmd/` wiring

Each `main.go` is thin: it parses flags, config file and environment with
viper (`architecture.md`, Components: invocation reference), constructs the
dependencies and hands off to the matching library package. Because every
main imports `common`, at least transitively, the `init` of `common/log.go`
installs the default JSON logger on stderr before `main` runs (`log.md` R3).

Each daemon binds every flag to an environment prefix of its own, so a flag
is also a config-file key and an environment variable, `--version` aside,
which cobra acts on before any binding, so only the command line sets it;
dnvctl binds only its env-backed global flags that way, in `ctl/`
(`dnvctl.md` CT9). Every root command, dnvctl's included, takes
`--version`, declared on the root alone, never inherited, with its version
read from `common.BuildVersion` (`architecture.md`, Components: invocation
reference). Every daemon parses its `--log-level` with
`common.ParseLogLevel`, sets it with `SetLogLevel` before its first record
and watches SIGUSR1 and SIGUSR2 with `common.WatchLogLevel` until it ends
(`log.md` R6, R13). Specifics:

* `cmd/dnvctl/main.go` sets the log level to Warn with `SetLogLevel` as its
  first statement (`log.md` R6), then hands off to `ctl.Execute`, whose
  root sets the `--log-level` (`dnvctl.md` CT7).
* `cmd/dnv-agent/main.go` is a cobra root command with the `dn`, `cn`,
  `check` and `collect` subcommands (`dnagent.md` CM1): `dn` and `cn` serve
  their roles, and `check` and `collect` dispatch to `agent/nodecheck`; the
  node check and the gather set the log level to Warn (`log.md` R6), read
  the node through the process's single `LimitedOsClient` and its
  `dnv_tgt` processes through a client of `agent/tgt` of their own, and
  end with an exit status of their own (`dnagent.md` CM5, CM6).
* `cmd/dnv-worker/main.go`, `cmd/dnv-gateway/main.go` and
  `cmd/dnv-cdc/main.go` each build a cobra root command without subcommands
  (`dnv-worker.md` CM1, `gateway.md` CM1, `cdc.md` CM1), build the
  `etcdutil` client and hand off to their package's `Run`: `worker.Run` owns
  the vote worker and the `ClusterConf` cache, `gateway.Run` serves the
  `Gateway` service, and `cdc.Run` owns the watcher, the per-host view
  registry and the NVMe/TCP listener.
* Interceptor wiring and the message limit per binary follow `grpc.md`,
  Wiring.
* The `build` target of the `Makefile` compiles every `cmd/` directory that
  holds Go sources into a binary of the same name under `bin/`, which
  `.gitignore` keeps out of the repository.
