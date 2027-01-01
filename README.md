# distributed-nvme (dnv)

dnv is a distributed NVMe-oF block storage system. It joins the raw disks
of disk nodes into storage pools, runs the volume logic (thin provisioning,
striping, a mirror of one to three copies, snapshots, clones, and the move
of a copy or of a whole volume while it serves) on controller nodes, and
exports virtual volumes to hosts over NVMe/TCP with native NVMe multipath
and ANA. The data plane of every disk node and controller node machine is
`dnv_tgt`, a program built on SPDK, the Storage Performance Development
Kit, which runs the storage stack and its NVMe/TCP target and initiator in
user space; a machine runs one `dnv_tgt` for each of its roles. etcd holds
all desired state, and the control-plane programs and the agents on the
nodes converge the data plane to it. Hosts use the Linux kernel's own
NVMe/TCP host.

dnv can be the data plane of a multi-tenant block storage system, for
example behind Kubernetes or OpenStack Cinder. It leaves the authentication
of users to the layer above. It promises that layer that a host never reads,
through the volumes of one storage pool, the data of another storage pool,
unless that layer exports the data there itself, for example with a
transfer. The promise covers only what a host reads through the volumes that
layer gives it, and it needs a trusted network and trusted root users on the
nodes.
[`doc/human/scope.md`](doc/human/scope.md#3-the-promise-one-pool-never-reads-another-pools-bytes)
lists what can break the promise: steps a caller gets wrong, steps an
operator forces and a known defect of a disk node's store. Root on a host can pose as another host and read
that host's volumes, which the promise does not cover, so keeping tenants
apart also needs hosts where a tenant has no root.
[The introduction](doc/human/introduction.md#status-and-limits) says who can
read what.

The programs:

- `dnv_tgt`, the data plane of a machine, one for its disk nodes and one
  for its controller node;
- `dnv-agent`, beside each `dnv_tgt`: a dn agent for each disk, a cn agent
  for each controller node, which build each node's part of the data plane
  in its `dnv_tgt`; it also checks a node before it joins and gathers a
  node's state for a bug report;
- `dnv-gateway`, the API server, which checks each request and writes it to
  etcd;
- `dnv-worker`, which makes the nodes follow etcd, judges health and runs the
  reactions, such as failover and leg repair;
- `dnv-cdc`, the NVMe-oF discovery service the hosts ask;
- `dnvctl`, the command line tool of the operator;
- `dnv-csi`, the Kubernetes CSI driver.

The documents for people who run dnv or build on it:

- [`doc/human/introduction.md`](doc/human/introduction.md) — what dnv is for,
  its programs, how it is built up and how it behaves, failover and the
  planned handover among it, with diagrams; what it needs, the release's
  status, and how to get and build it.
- [`doc/human/core_glossary.md`](doc/human/core_glossary.md) — the core words
  of dnv in plain language, the short list to read first.
- [`doc/human/scope.md`](doc/human/scope.md) — what dnv promises, the data
  loss it accepts, what it does not do, and every known limit of dnv with
  its state.
- [`doc/human/operations.md`](doc/human/operations.md) — the procedures an
  operator follows by hand, each with the steps that can lose data where
  there are any, and the test that checked it, or a note that none did:
  first how to read what is wrong across a cluster, then the forced-start
  guide, which brings back a group whose mirror does not start, and the
  procedures for nodes, `dnv_tgt`, the networks, pools, volumes, the control
  plane, Kubernetes and hosts, listed by subject at its top.
- [`doc/human/tutorial_all_in_one.md`](doc/human/tutorial_all_in_one.md) — dnv
  on one machine, run from its programs: the whole system, then a host
  connected to a volume with nvme-stas, every command complete.
- [`doc/human/tutorial_csi.md`](doc/human/tutorial_csi.md) — dnv under
  Kubernetes on one machine: a one-node Kubernetes gets its volumes from dnv
  through `dnv-csi`, every command complete.
- [`LICENSE`](LICENSE) — the MIT license dnv is released under.
- [`dataplane/THIRD_PARTY_NOTICES`](dataplane/THIRD_PARTY_NOTICES) — the
  licenses and copyright notices of SPDK, DPDK and ISA-L, which are built
  into `dnv_tgt`; a release archive carries the file beside `LICENSE`.

The design documents under `doc/llm/` are written for maintainers and LLM
agents. The directory `dataplane/` holds `dnv_tgt` itself: its build on
SPDK, dnv's own modules and its copy of SPDK's logical volume store, its
tests and its own documents, written for the developers of the data plane.

Report a flaw as an issue at
https://github.com/distributed-nvme/distributed-nvme/issues. An issue is
public, so for a flaw that lets someone read or change data that is not
theirs, open an issue that says only that and asks for a private contact.
