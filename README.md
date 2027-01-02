# distributed-nvme (dnv)

dnv is a distributed NVMe-oF block storage system. It joins the raw disks
of disk nodes into storage pools. Controller nodes run the volume logic:
thin provisioning, striping, a mirror of one to three copies, snapshots,
clones, and the move of a copy or of a whole volume while it serves. dnv
exports virtual volumes to hosts over NVMe/TCP, with native NVMe multipath
and ANA.

The data plane of every disk node machine and controller node machine is
`dnv_tgt`. It is a program built on SPDK, the Storage Performance
Development Kit. It runs the storage stack, with its NVMe/TCP target and
initiator, in user space. A machine runs one `dnv_tgt` for each of its
roles. etcd holds all desired state. The control-plane programs and the
agents on the nodes make the data plane match it. Hosts use the Linux
kernel's own NVMe/TCP host.

dnv can be the data plane of a multi-tenant block storage system, for
example behind Kubernetes or OpenStack Cinder. It leaves the authentication
of users to the layer above. It makes that layer one promise: through the
volumes of one storage pool, a host never reads the data of another storage
pool. The only exception is data that the layer exports there itself, for
example with a transfer. The promise covers only what a host reads through
the volumes that layer gives it. It needs a trusted network and trusted root
users on the nodes.
[`doc/human/scope.md`](doc/human/scope.md#3-the-promise-one-pool-never-reads-another-pools-bytes)
lists what can break the promise: steps a caller gets wrong, steps an
operator forces and a known defect of a disk node's store. Root on a host
can pose as another host and read that host's volumes. The promise does not
cover that, so keeping tenants apart also needs hosts where a tenant has no
root.
[The introduction](doc/human/introduction.md#status-and-limits) says who can
read what.

The programs:

- `dnv_tgt` is the data plane of a machine: one for its disk nodes and one
  for its controller node.
- `dnv-agent` runs beside each `dnv_tgt`: a dn agent for each disk, and a cn
  agent for each controller node. An agent builds its node's part of the
  data plane in its `dnv_tgt`. The same program also checks a node before it
  joins, and gathers a node's state for a bug report.
- `dnv-gateway` is the API server. It checks each request and writes it to
  etcd.
- `dnv-worker` makes the nodes follow etcd. It judges health and runs the
  reactions, such as failover and leg repair.
- `dnv-cdc` is the NVMe-oF discovery service that the hosts ask.
- `dnvctl` is the command line tool of the operator.
- `dnv-csi` is the Kubernetes CSI driver.

The documents for people who run dnv or build on it:

- [`doc/human/introduction.md`](doc/human/introduction.md) — what dnv is for,
  its programs, how it is built up and how it behaves, with diagrams. It
  covers failover and the planned handover. It also says what dnv needs,
  the release's status, and how to get and build dnv.
- [`doc/human/core_glossary.md`](doc/human/core_glossary.md) — the core words
  of dnv in plain language, the short list to read first.
- [`doc/human/scope.md`](doc/human/scope.md) — what dnv promises, the data
  loss it accepts, what it does not do, and every known limit of dnv with
  its state.
- [`doc/human/operations.md`](doc/human/operations.md) — the procedures an
  operator follows by hand. Each procedure names the steps that can lose
  data, where there are any. It also names the test that checked it, or
  says that none did. The document starts with how to read what is wrong
  across a cluster. Then comes the forced-start guide, which brings back a
  group whose mirror does not start. The procedures for nodes, `dnv_tgt`,
  the networks, pools, volumes, the control plane, Kubernetes and hosts
  follow. They are listed by subject at the top of the document.
- [`doc/human/tutorial_all_in_one.md`](doc/human/tutorial_all_in_one.md) — dnv
  on one machine, run from its programs: first the whole system, then a host
  connected to a volume with nvme-stas. Every command is complete.
- [`doc/human/tutorial_csi.md`](doc/human/tutorial_csi.md) — dnv under
  Kubernetes on one machine: a one-node Kubernetes gets its volumes from dnv
  through `dnv-csi`. Every command is complete.
- [`LICENSE`](LICENSE) — the MIT license dnv is released under.
- [`dataplane/THIRD_PARTY_NOTICES`](dataplane/THIRD_PARTY_NOTICES) — the
  licenses and copyright notices of SPDK, DPDK and ISA-L, which are built
  into `dnv_tgt`. A release archive carries the file beside `LICENSE`.

The design documents under `doc/llm/` are written for maintainers and LLM
agents. The directory `dataplane/` holds `dnv_tgt` itself: its build on
SPDK, dnv's own modules, its copy of SPDK's logical volume store, and its
tests. It also holds its own documents, which are written for the
developers of the data plane.

Report a flaw as an issue at
https://github.com/distributed-nvme/distributed-nvme/issues. An issue is
public. If a flaw lets someone read or change data that is not theirs, open
an issue that says only that, and ask in it for a private contact.
