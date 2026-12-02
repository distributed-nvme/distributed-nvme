# dnv on one machine

This tutorial runs a whole dnv system on one Linux machine and ends with a
50 GiB volume on that same machine, connected through nvme-stas. Every
command is complete: copy it, paste it, run it. Nothing is kept in shell
variables. The words are those of [`core_glossary.md`](core_glossary.md).

## What you build

One machine runs:

- the control plane: etcd, `dnv-gateway` (the API server), `dnv-worker`
  (the program that makes the nodes follow etcd) and `dnv-cdc` (the
  discovery service a host asks where its subsystems are);
- four dn agents, each a disk node over its own 10 GiB loop device;
- one cn agent, the controller node that runs the volume logic and exports
  the volume over NVMe/TCP;
- the host: nvme-stas on the same machine connects to the volume.

With `dnvctl` you create a cluster, the four disk nodes, the controller
node, a storage pool with RAID1 and one slice, a thin device of 50 GiB, a
subsystem and one namespace in it, and you let the host in.

Why four disk nodes: a storage pool create puts every leg of the pool on a
different disk node. A RAID1 pool with one slice has a meta group and a
data group, each with two legs, so it needs four disk nodes. Two disk
nodes would only hold a pool without redundancy. The two legs of a group
must also be in two locations, and a node's location is the host name of
its machine unless you name another, so each disk node here gets a
location of its own.

Everything listens on 127.0.0.1:

| program | listens on | files in the working directory |
|---|---|---|
| etcd | 2379 for clients, 2380 for peers | `etcd-data/`, `etcd.log`, `etcd.pid` |
| dnv-gateway | 29527 (gRPC) | `gateway.log`, `gateway.pid` |
| dnv-worker | nothing | `worker.log`, `worker.pid` |
| dnv-cdc | 8009 (NVMe/TCP discovery) | `cdc.log`, `cdc.pid` |
| dn agents dn0 to dn3 | gRPC 29900 to 29903; nvmet port ids 1 to 4 on NVMe/TCP ports 4301 to 4304 | `dn0.img` to `dn3.img`, `store-dn0/` to `store-dn3/`, `dn0.log` to `dn3.log`, `dn0.pid` to `dn3.pid` |
| cn agent cn0 | gRPC 29950; nvmet port id 5 on NVMe/TCP port 4420 | `store-cn0/`, `cn0.log`, `cn0.pid` |

The logs share the working directory with the agents' stores, the `store-`
directories in which each agent keeps the desired state it last accepted,
and with etcd's data, which fits a tutorial. In a deployment the logs go on
a filesystem of their own and are rotated, since dnv rotates nothing and a
disk the logs fill is one the stores and etcd cannot write
([the operations doc](operations.md#the-logs)). Every program but `dnvctl`
writes at the `info` log level, the least serious kind of record it writes,
unless its `--log-level` says `debug` or `warn`. To see the agents' reads of
the node while they run, send them SIGUSR1 with
`sudo pkill -USR1 -x dnv-agent`, which signals the five agent processes and
not the `sudo` that started each, and `sudo pkill -USR2 -x dnv-agent` to go
back.

The fixed names and identities:

| what | value |
|---|---|
| cluster | `c0` |
| storage pool | `sp0` |
| thin device | `td0`, 53687091200 bytes (50 GiB) |
| subsystem | `nqn.2026-10.com.example:sp0-ss0` |
| namespace | NSID 1, uuid `11111111-2222-4333-8444-555555555555` |
| host NQN | `nqn.2014-08.org.nvmexpress:uuid:aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee` |
| host id | `aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee` |

How the commands are written:

- All commands run in one terminal, in the directory that holds the
  binaries `etcd`, `dnv-gateway`, `dnv-worker`, `dnv-cdc`, `dnv-agent` and
  `dnvctl`; [Get dnv](introduction.md#get-dnv) says where they come from.
  Change into that directory once; every file the tutorial makes lands
  there.
- Commands that touch the kernel run with `sudo`. The control plane and
  `dnvctl` run as you.
- A long-running program goes to the background with a log file and a pid
  file, the file that holds its process id, which the teardown uses to stop
  it. On the machines of a real cluster each one runs as a systemd service
  instead: `deploy/systemd/` holds a unit for each of these programs but
  etcd, and an example unit for etcd, and `deploy/dnv/` an example of the
  settings file of each of these dnv programs and of `dnvctl`; no unit
  starts until you start or enable it. The operations doc says how to
  install them:
  [Set up the control plane](operations.md#set-up-the-control-plane) for
  etcd, the gateway, the worker and the cdc, and
  [Prepare a node](operations.md#prepare-a-node) for the agents.
- Every `dnvctl` command names the gateway and the cluster, and the pool
  where it acts on one: `--gateway-address 127.0.0.1:29527 --cluster c0
  --sp sp0`. Each `dnvctl` command below prints one JSON document; the
  checks pick the field to look at with `grep`.
- The tutorial changes the machine: it installs packages, loads kernel
  modules, writes udev rules, masks a systemd unit and replaces the
  nvme-stas settings. Use a test machine. The teardown at the end puts
  back most of it; what stays is named there.

## Prerequisites

The tools, on Ubuntu or Debian:

<!-- test
timeout 900
-->
```
sudo apt-get install -y nvme-cli mdadm nvme-stas dmsetup thin-provisioning-tools
```

On another distribution install the same tools: `nvme` from nvme-cli,
`mdadm`, nvme-stas with its two daemons `stafd` and `stacd`, `dmsetup`,
`thin_dump` from thin-provisioning-tools, and `losetup` from util-linux.
nvme-stas must be a 2.x version, the one dnv is tested with; 3.x is untested
with dnv:

<!-- test
has nvme-stas 2.
-->
```
sudo stafd --version
```

Kernel modules and configfs. The agents load nothing themselves. The last
line must print `Y`: the kernel's native NVMe multipath is what joins a
host's paths into one device and carries the ANA state.

<!-- test
out Y
-->
```
sudo modprobe -a nvmet nvmet-tcp nvme-tcp nvme-fabrics loop dm-thin-pool raid1
mountpoint -q /sys/kernel/config || sudo mount -t configfs none /sys/kernel/config
cat /sys/module/nvme_core/parameters/multipath
```

A module loaded this way is gone after a reboot. A machine of a real
cluster loads its modules at every boot from the files of
`deploy/modules-load.d/`, one for a disk node, one for a controller node
and one for a host, copied into `/etc/modules-load.d`: the operations doc
says so in [Prepare a node](operations.md#prepare-a-node) for a node and in
[Give hosts the cdc addresses](operations.md#give-hosts-the-cdc-addresses)
for a host. This test machine goes without them.

The udev rules. The controller node assembles its RAID1 arrays itself.
The system's own udev rules would race it for an array it is creating, and
on this one kernel they would also assemble half arrays from the
superblocks that the disk nodes' devices carry, and read what hosts write
as file systems, LVM volumes or caches. The three rule files in
`deploy/udev/` keep them off dnv's devices;
[the operations doc](operations.md#install-the-udev-rules-on-a-node) says
what each one does. The unpacked folder of a release after 0.1 holds
`deploy/`; a build has it in the repository, so copy it from there into
this directory. 0.1 cannot run this tutorial
([Get dnv](introduction.md#get-dnv)).

```
sudo install -m 0644 deploy/udev/*.rules /etc/udev/rules.d/
sudo udevadm control --reload
```

A node of a real cluster also sets lvm2 and mdadm.conf as the operations
doc says, and a controller node switches off the system's own md check
there; this test machine goes without those settings.

One connector. nvme-cli installs a unit that connects to every subsystem a
discovery change announces. nvme-stas is the only connector in this
tutorial, so mask that unit:

```
sudo systemctl mask nvmf-connect@.service nvmf-connect.target
```

## Disks

Four sparse files of 10 GiB, one loop device each. A sparse file takes
disk space only where something is written: a disk node zeroes a whole
meta side and the first blocks of a data side, and the rest stays unwritten
until a host writes.

<!-- test
has /dev/loop
-->
```
truncate -s 10G dn0.img dn1.img dn2.img dn3.img
sudo losetup --find --show dn0.img
sudo losetup --find --show dn1.img
sudo losetup --find --show dn2.img
sudo losetup --find --show dn3.img
```

Each line prints the loop device it attached, `/dev/loop0` and so on. The
numbers differ from machine to machine, so later commands look a device up
from its file name with `losetup -j`, which prints the device, a colon and
the file.

## Control plane

etcd, with the two request caps dnv needs and automatic compaction of its
history:

```
nohup ./etcd --name dnv --data-dir ./etcd-data \
  --listen-client-urls http://127.0.0.1:2379 --advertise-client-urls http://127.0.0.1:2379 \
  --listen-peer-urls http://127.0.0.1:2380 --initial-advertise-peer-urls http://127.0.0.1:2380 \
  --initial-cluster dnv=http://127.0.0.1:2380 \
  --max-txn-ops=1024 --max-request-bytes=33554432 --auto-compaction-retention=1h \
  > etcd.log 2>&1 & echo $! > etcd.pid
```

The gateway, the worker and the cdc. The worker waits a grace window after
it registers, so that workers starting together share the work without a
switch; alone, the wait only delays, so the tutorial shortens it.

```
nohup ./dnv-gateway --grpc-address 127.0.0.1:29527 --etcd-endpoints 127.0.0.1:2379 \
  > gateway.log 2>&1 & echo $! > gateway.pid
nohup ./dnv-worker --etcd-endpoints 127.0.0.1:2379 --vote-interval 2 --vote-grace-time 6 \
  > worker.log 2>&1 & echo $! > worker.pid
nohup ./dnv-cdc --etcd-endpoints 127.0.0.1:2379 --tr-addr 127.0.0.1 --tr-svc-id 8009 \
  > cdc.log 2>&1 & echo $! > cdc.pid
```

Check: the gateway answers through etcd with an empty cluster list, and
the cdc has read etcd and listens.

<!-- test
wait 30
out {"cluster_name":[],"page_token":""}
out 1
-->
```
./dnvctl --gateway-address 127.0.0.1:29527 cluster list
grep -c '"cdc scan complete"' cdc.log
```

The first prints `{"cluster_name":[],"page_token":""}`; if it says
UNAVAILABLE instead, the gateway is still starting, so run it again a
second later. The second prints `1` once the cdc has read etcd; if it
prints `0`, wait a moment and run it again, and if it stays `0`, read
`cdc.log`, where a cdc that could not listen says so.

## Agents

An agent keeps its local state under a directory of its own, which must
exist before it starts. The agents run as root; `sudo -v` asks for your
password once, so that the background starts below need no prompt.

```
mkdir -p store-dn0 store-dn1 store-dn2 store-dn3 store-cn0
sudo -v
```

First, the node check: the agent program reads the machine as a disk node
and as a controller node and reports what an agent needs, one line each.
It starts no agent and changes nothing, but for one small file and loop
device it makes and removes again as a controller node, and the folder of
that file when it is not there.

<!-- test
has 0 failures
-->
```
sudo ./dnv-agent check dn --disk $(sudo losetup -j dn0.img | cut -d: -f1)
sudo ./dnv-agent check cn --ignore-host-disconnection
```

The check of the controller node takes the flag the cn agent below runs
with. `--ignore-host-disconnection` lets the cn agent start on a kernel
that cannot end a host's connection to the controller node, as the kernels
of most distributions cannot, Ubuntu's among them: their NVMe target is
built without the debug option that shows each host's connection. What is
lost: a host that you take off a subsystem's list with
`dnvctl ss set-hosts` keeps its connection and its IO until it
disconnects, so two hosts can write one volume. Where the check's
`nvmet host cut (debugfs)` line reads `ok`, the flag changes nothing.

Each must end with `0 failures`; fix any `FAIL` line by its `fix:` line
before you go on. Some `WARN` lines are normal on a machine like this one,
such as modules that a reboot would not load again, no `AUTO -all` in
mdadm.conf, the system's md check timers not masked, or, on a kernel that
cannot end a host's connection, `nvmet host cut (debugfs)`;
[operations](operations.md#check-a-node-before-it-joins) says what each
means.

Four dn agents, each with its own gRPC address, nvmet port id, NVMe/TCP
port, store and disk:

```
sudo nohup ./dnv-agent dn --grpc-address 127.0.0.1:29900 \
  --tr-type tcp --adr-fam ipv4 --tr-addr 127.0.0.1 --tr-svc-id 4301 --nvmet-port-id 1 \
  --local-store ./store-dn0 --disk $(sudo losetup -j dn0.img | cut -d: -f1) \
  > dn0.log 2>&1 & echo $! > dn0.pid
sudo nohup ./dnv-agent dn --grpc-address 127.0.0.1:29901 \
  --tr-type tcp --adr-fam ipv4 --tr-addr 127.0.0.1 --tr-svc-id 4302 --nvmet-port-id 2 \
  --local-store ./store-dn1 --disk $(sudo losetup -j dn1.img | cut -d: -f1) \
  > dn1.log 2>&1 & echo $! > dn1.pid
sudo nohup ./dnv-agent dn --grpc-address 127.0.0.1:29902 \
  --tr-type tcp --adr-fam ipv4 --tr-addr 127.0.0.1 --tr-svc-id 4303 --nvmet-port-id 3 \
  --local-store ./store-dn2 --disk $(sudo losetup -j dn2.img | cut -d: -f1) \
  > dn2.log 2>&1 & echo $! > dn2.pid
sudo nohup ./dnv-agent dn --grpc-address 127.0.0.1:29903 \
  --tr-type tcp --adr-fam ipv4 --tr-addr 127.0.0.1 --tr-svc-id 4304 --nvmet-port-id 4 \
  --local-store ./store-dn3 --disk $(sudo losetup -j dn3.img | cut -d: -f1) \
  > dn3.log 2>&1 & echo $! > dn3.pid
```

The cn agent. Its NVMe/TCP port differs from the disk nodes', so it takes
an nvmet port id of its own:

```
sudo nohup ./dnv-agent cn --grpc-address 127.0.0.1:29950 \
  --tr-type tcp --adr-fam ipv4 --tr-addr 127.0.0.1 --tr-svc-id 4420 --nvmet-port-id 5 \
  --local-store ./store-cn0 --ignore-host-disconnection \
  > cn0.log 2>&1 & echo $! > cn0.pid
```

Check: five agents have started, a second after the starts. An agent first
logs "agent node versions", the version of the program, the kernel release
and, for the cn agent, the mdadm version. Where the check's
`nvmet host cut (debugfs)` line warned, the cn agent then logs one
warning, "agent host cut disabled", with the same causes: it runs without
ending the connections of hosts taken off a list, as the flag allows.
Without the flag it would not start there, and its log would hold an error
that names the same causes. Then an agent logs "agent serving" as soon as
it answers calls, and "agent started" once it has rebuilt the node from
its local files; until then it answers the worker's check rounds with
"starting". A new node has nothing to rebuild, so the two lines come
together here.

<!-- test
wait 30
out dn0.log
out dn1.log
out dn2.log
out dn3.log
out cn0.log
-->
```
grep -l '"agent started"' dn0.log dn1.log dn2.log dn3.log cn0.log
```

It prints the five file names.

## Cluster and nodes

The cluster, at the default extent size of 1 GiB:

```
./dnvctl --gateway-address 127.0.0.1:29527 cluster create --name c0
```

The four disk nodes and the controller node. A node's name is the gRPC
address of its agent, and the transport values repeat the agent's flags.
The gateway asks the agent for its size and for the host name of the
machine at once, so the agent must be running. A node created with no
location takes that host name as its location, so on one machine all four
disk nodes would be one location, and the RAID1 pool below would be
refused. Each disk node therefore gets a location of its own, `dn0` to
`dn3`. The two copies of each group are then on two disks of this one
machine, not on two machines. The controller node keeps the host name as
its location. Do not move a side between these disk nodes with a
migration: two disk nodes of one machine must never hold the two sides of
one leg. The gateway stores each disk node's host name and passes over
the old side's machine, so a migration on this machine is refused, unless
the machine's host name is `localhost` or `localhost.localdomain`, which
the gateway does not store.

```
./dnvctl --gateway-address 127.0.0.1:29527 --cluster c0 dn create --addr 127.0.0.1:29900 --tr-addr 127.0.0.1 --tr-svc-id 4301 --location dn0
./dnvctl --gateway-address 127.0.0.1:29527 --cluster c0 dn create --addr 127.0.0.1:29901 --tr-addr 127.0.0.1 --tr-svc-id 4302 --location dn1
./dnvctl --gateway-address 127.0.0.1:29527 --cluster c0 dn create --addr 127.0.0.1:29902 --tr-addr 127.0.0.1 --tr-svc-id 4303 --location dn2
./dnvctl --gateway-address 127.0.0.1:29527 --cluster c0 dn create --addr 127.0.0.1:29903 --tr-addr 127.0.0.1 --tr-svc-id 4304 --location dn3
./dnvctl --gateway-address 127.0.0.1:29527 --cluster c0 cn create --addr 127.0.0.1:29950 --tr-addr 127.0.0.1 --tr-svc-id 4420
```

A machine whose host name is not a valid location, such as the kernel's
`(none)`, refuses the controller node's create too; give the machine a
name, or pass a `--location` to that create as well
([the operations doc](operations.md#choose-a-nodes-location)).

The controller node's budget, the space of the pools whose cntlrs it may
hold, is read at this create from the `--capacity` its cn agent was started
with; the tutorial leaves it unset, so the node takes the default, the
largest budget, 64 TiB, and no call changes a budget afterwards, so a
deployment sets `--capacity` on every cn agent before its node's create.
Every cntlr of a pool, the primary and each standby, takes the size of all
the pool's groups from its controller node's budget, and each leg takes the
size of its own group from its disk node. So the space a cluster can give
pools is at most the smaller of two bounds: the free space of its disk nodes
divided by the legs of a group, and its controller nodes' budgets divided
by the cntlrs of a pool.

Check: a disk node has nine extents. A 10 GiB disk minus the 256 MiB the
disk node keeps for its header, its record of which extents each side holds
and its metadata area holds nine
whole 1 GiB extents.

<!-- test
has "free_ext_cnt":"9"
has "total_ext_cnt":"9"
-->
```
./dnvctl --gateway-address 127.0.0.1:29527 --cluster c0 dn get --addr 127.0.0.1:29900 | grep -o '"[a-z_]*ext_cnt":"[0-9]*"'
```

It prints `"free_ext_cnt":"9"` and `"total_ext_cnt":"9"`.

Check: what the cluster can give a RAID1 pool of one cntlr and one slice,
the pool below. Four disk nodes of nine free extents, in four locations,
can hold 18 extents of groups with two legs each, while the controller
node's budget holds 64 TiB, so the disks are the limit; and the first data
group of such a pool is sure of nine extents.

<!-- test
has "largest_init_ext_cnt":"9"
has "limit":"CAPACITY_LIMIT_DN_SPACE"
has "placeable_bytes":"19327352832"
-->
```
./dnvctl --gateway-address 127.0.0.1:29527 cluster get-capacity --name c0 --leg-cnt 2 --cntlr-cnt 1 --slice-cnt 1 | grep -o '"largest_init_ext_cnt":"[0-9]*"\|"limit":"[A-Z_]*"\|"placeable_bytes":"[0-9]*"'
```

It prints `"largest_init_ext_cnt":"9"`, `"limit":"CAPACITY_LIMIT_DN_SPACE"`
and `"placeable_bytes":"19327352832"`, 18 GiB.

Check: the worker has made each node follow its record. The agent's own
report shows every row OK: on a disk node the disk, the disk node's header
on it with its record of which extents each side holds, the nvmet port and
the agent's local files, four rows; on the controller node the port, the
agent's local files and its write cache device, three rows. The worker
reaches a new node within a few seconds, and until then the count is 0.
Repeat until the counts are 4, 4, 4, 4 and 3.

<!-- test
wait 60
out 4
out 4
out 4
out 4
out 3
-->
```
./dnvctl --gateway-address 127.0.0.1:29527 --cluster c0 dn inspect --addr 127.0.0.1:29900 | grep -o RES_STATUS_OK | wc -l
./dnvctl --gateway-address 127.0.0.1:29527 --cluster c0 dn inspect --addr 127.0.0.1:29901 | grep -o RES_STATUS_OK | wc -l
./dnvctl --gateway-address 127.0.0.1:29527 --cluster c0 dn inspect --addr 127.0.0.1:29902 | grep -o RES_STATUS_OK | wc -l
./dnvctl --gateway-address 127.0.0.1:29527 --cluster c0 dn inspect --addr 127.0.0.1:29903 | grep -o RES_STATUS_OK | wc -l
./dnvctl --gateway-address 127.0.0.1:29527 --cluster c0 cn inspect --addr 127.0.0.1:29950 | grep -o RES_STATUS_OK | wc -l
```

## Storage pool

RAID1, one slice, one cntlr, and a data group of two extents on each of
its legs. The first meta group, which holds the thin pool's metadata, is
always one extent, and the call that creates the pool takes no size for it;
auto-grow can add further meta groups later.

```
./dnvctl --gateway-address 127.0.0.1:29527 --cluster c0 --sp sp0 sp create --redund raid1 --slice-cnt 1 --cntlr-cnt 1 --init-ext-cnt 2
```

What happens now: the worker sends each of the four disk nodes its side. A
disk node zeroes what must read as zeros, a whole meta side and the first
blocks of a data side; the worker then marks the side provisioned, and the
disk node exports the side over NVMe/TCP. The controller node holds the pool's
one cntlr, so it is the primary: it connects the four sides, assembles the two
RAID1 arrays and builds the slice's thin pool.

Check: four sides provisioned, one primary. Zeroing the two meta sides
takes some seconds; repeat until the counts are 4 and 1.

<!-- test
wait 180
out 4
out 1
-->
```
./dnvctl --gateway-address 127.0.0.1:29527 --cluster c0 --sp sp0 sp get | grep -o '"provisioned":true' | wc -l
./dnvctl --gateway-address 127.0.0.1:29527 --cluster c0 --sp sp0 sp get | grep -o '"primary":true' | wc -l
```

The pool holds about 2 GiB of real data space. The 50 GiB of the thin
device below are virtual: a block a host never wrote reads as zeros and
takes no space. When the thin pool passes half of its space, the worker
adds a data group on its own (auto-grow), as long as two disk nodes have
free extents; when they are full, a write to a new block fails.

## Volume and export

The thin device:

```
./dnvctl --gateway-address 127.0.0.1:29527 --cluster c0 --sp sp0 td create --name td0 --size 53687091200
```

Check: the primary has created it. Repeat until it prints
`"created":true`.

<!-- test
wait 60
out "created":true
-->
```
./dnvctl --gateway-address 127.0.0.1:29527 --cluster c0 --sp sp0 td list | grep -o '"created":[a-z]*'
```

The subsystem, with the host's NQN as its one allowed host, and the
namespace over the thin device with the fixed uuid:

```
./dnvctl --gateway-address 127.0.0.1:29527 --cluster c0 --sp sp0 ss create --nqn nqn.2026-10.com.example:sp0-ss0 --hosts nqn.2014-08.org.nvmexpress:uuid:aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee
./dnvctl --gateway-address 127.0.0.1:29527 --cluster c0 --sp sp0 ns create --nqn nqn.2026-10.com.example:sp0-ss0 --idx 1 --td td0 --uuid 11111111-2222-4333-8444-555555555555
```

Check: the subsystem lists the namespace.

<!-- test
out "dev_uuid":"11111111-2222-4333-8444-555555555555"
-->
```
./dnvctl --gateway-address 127.0.0.1:29527 --cluster c0 --sp sp0 ss list | grep -o '"dev_uuid":"[^"]*"'
```

It prints `"dev_uuid":"11111111-2222-4333-8444-555555555555"`.

## Host

First a plain discovery read. The cdc shows a host exactly the subsystems
whose allowed hosts name it, so the read carries the host NQN and host id:

<!-- test
has nqn.2014-08.org.nvmexpress.discovery
has nqn.2026-10.com.example:sp0-ss0
has 8009
has 4420
-->
```
sudo nvme discover -t tcp -a 127.0.0.1 -s 8009 -q nqn.2014-08.org.nvmexpress:uuid:aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee -I aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee
```

It prints two records. The first is the cdc's record of itself: the
well-known discovery NQN at `127.0.0.1` port `8009`. The second is the
subsystem's NQN at `127.0.0.1` port `4420`, the controller node's port.

nvme-stas. Back up its three files, write the host identity, point its
discovery daemon at the cdc with a persistent connection, and let its
connector connect every subsystem the cdc lists and disconnect only what
it connected itself. The last setting matters here: the controller node's
own connections to the disk nodes live on this same kernel.

```
sudo cp /etc/stas/stafd.conf /etc/stas/stafd.conf.dnv-bak
sudo cp /etc/stas/stacd.conf /etc/stas/stacd.conf.dnv-bak
test -f /etc/stas/sys.conf && sudo cp /etc/stas/sys.conf /etc/stas/sys.conf.dnv-bak
sudo tee /etc/stas/sys.conf >/dev/null <<'EOF'
[Host]
nqn = nqn.2014-08.org.nvmexpress:uuid:aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee
id = aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee
EOF
sudo tee /etc/stas/stafd.conf >/dev/null <<'EOF'
[Global]
tron=false
hdr-digest=false
data-digest=false
kato=10
ignore-iface=false
ip-family=ipv4
pleo=disabled

[Service Discovery]
zeroconf=disabled

[Discovery controller connection management]
persistent-connections=true

[Controllers]
controller = transport=tcp;traddr=127.0.0.1;trsvcid=8009
EOF
sudo tee /etc/stas/stacd.conf >/dev/null <<'EOF'
[Global]
tron=false
hdr-digest=false
data-digest=false
ip-family=ipv4

[I/O controller connection management]
disconnect-scope=only-stas-connections
disconnect-trtypes=tcp
connect-attempts-on-ncc=0

[Controllers]
EOF
sudo systemctl restart stafd stacd
```

The two restart together here, before stacd holds any path to the volume.
Afterwards never restart stafd while stacd runs, nor start stacd while stafd
is down: stacd reads a stafd that stays away as an empty discovery log, and
its start or its next reconfiguration, the pass in which it matches its
connections to the discovery log, which a reload, a removed controller, a
device audit or one of its timers starts, then drops every path it made,
since `disconnect-scope` above lets it disconnect what it connected. To
restart stafd, stop stacd first, which keeps its connections when it stops;
restart stafd; once `stafctl adlp -d` shows the cdc's address with its
`connected` field `True`, and the subsystem's NQN among the records the
cdc gave, start stacd ([Restart nvme-stas](operations.md#restart-nvme-stas)
gives the steps).

Check: the discovery daemon lists the cdc, and the connector, which
connects only to what the cdc's discovery log names, holds a connection to
the subsystem. The two need a few seconds; repeat until each lists one
controller.

<!-- test
wait 60
has 8009
has 4420
-->
```
sudo stafctl ls
sudo stacctl ls
```

The first lists a controller at `127.0.0.1` port `8009`, the second one at
port `4420` with the subsystem's NQN.

Check: the volume is a block device of 50 GiB.

<!-- test
wait 30
has 53.69
line 53687091200
-->
```
sudo nvme list
ls -l /dev/disk/by-id/nvme-uuid.11111111-2222-4333-8444-555555555555
sudo blockdev --getsize64 /dev/disk/by-id/nvme-uuid.11111111-2222-4333-8444-555555555555
```

The list shows the volume, 53.69 GB, and four small namespaces beside it:
the controller node's own connections to the disk nodes' sides, which live
on this kernel too. The link points at the volume's device, and the size
is `53687091200`.

Check: IO goes through the whole stack. Write 4 MiB of random bytes, drop
the page cache so that the read goes to the device, and read them back.

<!-- test
same-first-word
-->
```
head -c 4194304 /dev/urandom > sample.bin
sudo dd if=sample.bin of=/dev/disk/by-id/nvme-uuid.11111111-2222-4333-8444-555555555555 bs=1M conv=fsync
sync; echo 3 | sudo tee /proc/sys/vm/drop_caches >/dev/null
sudo dd if=/dev/disk/by-id/nvme-uuid.11111111-2222-4333-8444-555555555555 bs=1M count=4 | sha256sum
sha256sum sample.bin
```

The two sums are the same.

## Teardown

In the order a holder goes before what it holds. The host first: stop
nvme-stas, which keeps its connections when it stops, so disconnect them
by hand.

```
sudo systemctl stop stacd stafd
sudo nvme disconnect -n nqn.2026-10.com.example:sp0-ss0
sudo nvme disconnect -n nqn.2014-08.org.nvmexpress.discovery
```

The objects, inner first: the namespace, the subsystem, the thin device,
then the pool. A pool delete returns at once and the worker takes the pool
apart in the background (the drain): it first takes the cntlr off the
controller node, whose agent then removes the namespace device, the thin
pool, the two arrays and its four connections to the sides, and it then
frees the disk nodes' extents, so that each disk node's agent removes its
side. The first loop waits until the pool's record is gone.

```
./dnvctl --gateway-address 127.0.0.1:29527 --cluster c0 --sp sp0 ns delete --nqn nqn.2026-10.com.example:sp0-ss0 --idx 1
./dnvctl --gateway-address 127.0.0.1:29527 --cluster c0 --sp sp0 ss delete --nqn nqn.2026-10.com.example:sp0-ss0
./dnvctl --gateway-address 127.0.0.1:29527 --cluster c0 --sp sp0 td delete --name td0
./dnvctl --gateway-address 127.0.0.1:29527 --cluster c0 --sp sp0 sp delete
while ./dnvctl --gateway-address 127.0.0.1:29527 --cluster c0 --sp sp0 sp get >/dev/null 2>&1; do sleep 1; done
```

A side can go while the controller node is still taking its stack down;
its agent then finishes on a later pass, which the worker drives as long
as the controller node's record exists. So wait until the kernel holds
nothing of the pool before the nodes are deleted:

<!-- test
lacks : active
lacks : inactive
-->
```
while sudo dmsetup ls | grep -q dnv-; do sleep 1; done
while sudo nvme list-subsys 2>/dev/null | grep -q dnv; do sleep 1; done
cat /proc/mdstat
```

`/proc/mdstat` lists no array.

The nodes and the cluster. A node delete asks the node's agent to show
that the node is clean, and is refused until the agent's latest report
shows it, which can come some seconds after the kernel is clean, or about
30 seconds later on a disk node whose agent waits for an NVMe-oF export
to age ([Remove a node](operations.md#remove-a-node)). So each delete
runs again until it passes, for 90 seconds at most:

```
for i in $(seq 90); do ./dnvctl --gateway-address 127.0.0.1:29527 --cluster c0 cn delete --addr 127.0.0.1:29950 && break; sleep 1; done
for a in 127.0.0.1:29900 127.0.0.1:29901 127.0.0.1:29902 127.0.0.1:29903; do
  for i in $(seq 90); do ./dnvctl --gateway-address 127.0.0.1:29527 --cluster c0 dn delete --addr $a && break; sleep 1; done
done
./dnvctl --gateway-address 127.0.0.1:29527 cluster delete --name c0
```

The programs, agents first, then the control plane. Each loop waits until
the processes of the pid files are gone, since a program finishes its
current work before it exits, which can take some seconds.

```
sudo kill $(cat dn0.pid dn1.pid dn2.pid dn3.pid cn0.pid)
for f in dn0.pid dn1.pid dn2.pid dn3.pid cn0.pid; do while [ -e /proc/$(cat $f) ]; do sleep 1; done; done
kill $(cat cdc.pid worker.pid gateway.pid etcd.pid)
for f in cdc.pid worker.pid gateway.pid etcd.pid; do while [ -e /proc/$(cat $f) ]; do sleep 1; done; done
```

The nvmet ports the agents built outlive them, and so do the two host
entries, the tutorial host's and the controller node's. Each port's two
ANA groups go before the port:

```
for p in 1 2 3 4 5; do sudo rmdir /sys/kernel/config/nvmet/ports/$p/ana_groups/3 /sys/kernel/config/nvmet/ports/$p/ana_groups/2 /sys/kernel/config/nvmet/ports/$p; done
sudo rmdir /sys/kernel/config/nvmet/hosts/nqn.2014-08.org.nvmexpress:uuid:aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee /sys/kernel/config/nvmet/hosts/nqn.2024-01.io.dnv:1:*
```

The loop devices and the files:

```
for f in dn0.img dn1.img dn2.img dn3.img; do sudo losetup -d $(sudo losetup -j $f | cut -d: -f1); done
sudo rm -rf store-dn0 store-dn1 store-dn2 store-dn3 store-cn0 etcd-data
rm -f dn0.img dn1.img dn2.img dn3.img sample.bin
rm -f etcd.log gateway.log worker.log cdc.log dn0.log dn1.log dn2.log dn3.log cn0.log
rm -f etcd.pid gateway.pid worker.pid cdc.pid dn0.pid dn1.pid dn2.pid dn3.pid cn0.pid
```

The udev rules, the unit and the nvme-stas files:

```
sudo rm -f /etc/udev/rules.d/58-dnv-dm.rules /etc/udev/rules.d/63-dnv-md.rules /etc/udev/rules.d/63-zz-dnv-md-array.rules
sudo udevadm control --reload
sudo systemctl unmask nvmf-connect@.service nvmf-connect.target
sudo mv /etc/stas/stafd.conf.dnv-bak /etc/stas/stafd.conf
sudo mv /etc/stas/stacd.conf.dnv-bak /etc/stas/stacd.conf
if test -f /etc/stas/sys.conf.dnv-bak; then sudo mv /etc/stas/sys.conf.dnv-bak /etc/stas/sys.conf; else sudo rm -f /etc/stas/sys.conf; fi
```

The machine is as it was, except for the packages installed at the start; the
kernel modules, which stay loaded until a reboot; the configfs mount, if the
tutorial made one: on Ubuntu, systemd mounts configfs at boot and the
tutorial's mount step then does nothing; the two nvme-stas daemons, `stafd` and
`stacd`, which stay stopped until they are started again, by you or, if their
units are enabled, at the next boot; the directory `/run/dnv-thin-dump`,
which the controller node's agent made for `thin_dump`; and the directory
`/run/dnv`, with the agent's write cache file in it and the loop device
over that file, which the controller node's agent made for its volumes'
write cache. All three go at a reboot.
