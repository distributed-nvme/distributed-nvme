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
- the data plane: two `dnv_tgt` processes, the program built on SPDK that
  holds every block device of dnv and serves NVMe over TCP. One runs in the
  disk node role and serves all four disk nodes of the machine; the other
  runs in the controller node role;
- four dn agents, each a disk node over its own 10 GiB image file, all four
  in the disk node role's `dnv_tgt`;
- one cn agent, the controller node, which builds the volume in the
  controller node role's `dnv_tgt` and exports it over NVMe/TCP;
- the host: nvme-stas on the same machine connects to the volume through
  the kernel's NVMe/TCP host.

With `dnvctl` you create a cluster, the four disk nodes and the controller
node. Then you create a storage pool with two legs in each group and one
slice, and a thin device of 50 GiB. Last you create a subsystem and one
namespace in it, and you let the host in.

Why four disk nodes: a storage pool create puts every leg of the pool on a
different disk node. A pool with one slice has a metadata group and a data
group. With two legs in each group, the pool keeps two copies of every
block and needs four disk nodes. Two disk nodes would only hold a pool of
one leg in each group, without redundancy. The two legs of a group must
also be in two locations. A node's location is the host name of its machine
unless you name another. So each disk node here gets a location of its own.

Everything listens on 127.0.0.1:

| program | listens on | files in the working directory |
|---|---|---|
| etcd | 2379 for clients, 2380 for peers | `etcd-data/`, `etcd.log`, `etcd.pid` |
| dnv-gateway | 29527 (gRPC) | `gateway.log`, `gateway.pid` |
| dnv-worker | nothing | `worker.log`, `worker.pid` |
| dnv-cdc | 8009 (NVMe/TCP discovery) | `cdc.log`, `cdc.pid` |
| dnv_tgt, disk node role | its RPC socket `/run/dnv-tgt-dn/tgt.sock`; NVMe/TCP ports 4301 to 4304, one for each dn agent | `tgt-dn.log`, `tgt-dn.pid` |
| dnv_tgt, controller node role | its RPC socket `/run/dnv-tgt-cn/tgt.sock`; NVMe/TCP port 4420 | `tgt-cn.log`, `tgt-cn.pid` |
| dn agents dn0 to dn3 | gRPC 29900 to 29903 | `dn0.img` to `dn3.img`, `store-dn0/` to `store-dn3/`, `dn0.log` to `dn3.log`, `dn0.pid` to `dn3.pid` |
| cn agent cn0 | gRPC 29950 | `store-cn0/`, `cn0.log`, `cn0.pid` |

An agent listens on nothing for NVMe/TCP itself: it tells its role's
`dnv_tgt` to listen on its NVMe/TCP port, and `dnv_tgt` serves the IO.

The logs share the working directory with the agents' stores and with etcd's
data, which fits a tutorial. The agents' stores are the `store-`
directories, in which each agent keeps the desired state it last accepted.
In a deployment the logs go on a filesystem of their own and are rotated.
The reason: dnv rotates nothing, and a disk that the logs fill is one the
stores and etcd cannot write ([the operations doc](operations.md#the-logs)).
Every Go program of dnv but `dnvctl` writes at the `info` log level, the
least serious kind of record it writes, unless its `--log-level` says
`debug` or `warn`. To see the agents' reads of the node while they run, send
them SIGUSR1 with `sudo pkill -USR1 -x dnv-agent`. That command signals the
five agent processes and not the `sudo` that started each. To go back, run
`sudo pkill -USR2 -x dnv-agent`.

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

- All commands run in one terminal, in the directory that holds the programs
  `etcd`, `dnv-gateway`, `dnv-worker`, `dnv-cdc`, `dnv-agent`, `dnvctl` and
  `dnv_tgt`, and the `deploy/` directory. [Get dnv](introduction.md#get-dnv)
  says where they come from. The unpacked folder of a release after 0.1
  holds them all but etcd. A build has the six Go programs in its `bin/`. It
  has the `dnv_tgt` of the release where `make dataplane-release` links it,
  `dataplane/build-rel/product/bin/dnv_tgt`. It has `deploy/` in the
  repository. Copy them from there. Release 0.1 cannot run this tutorial.
  Change into that directory once; every file the tutorial makes lands
  there.
- Commands that need root run with `sudo`: the two `dnv_tgt` processes,
  the agents, and what touches the kernel. The control plane and `dnvctl`
  run as you.
- A long-running program goes to the background with a log file and a pid
  file. The pid file holds its process id, which the teardown uses to stop
  it. On the machines of a real cluster each one runs as a systemd service
  instead. `deploy/systemd/` holds a unit for each of these programs but
  etcd, and an example unit for etcd. The unit
  `deploy/systemd/dnv-tgt@.service` runs one role's `dnv_tgt`. The unit
  `deploy/systemd/dnv-node-prep.service` prepares the machine for `dnv_tgt`
  at boot. `deploy/dnv/` holds an example of the settings file of each of
  these programs and of `dnvctl`. No unit starts until you start or enable
  it. The operations doc says how to install them.
  [Set up the control plane](operations.md#set-up-the-control-plane) is for
  etcd, the gateway, the worker and the cdc.
  [Prepare a node](operations.md#prepare-a-node) is for the data plane and
  the agents. The commands below that start `dnv_tgt` are those the unit
  runs, with this tutorial's settings.
- Every `dnvctl` command names the gateway, the cluster it acts on, and the
  pool where it acts on one:
  `--gateway-address 127.0.0.1:29527 --cluster c0 --sp sp0`. Each `dnvctl`
  command below prints one JSON document; the checks pick the field to look
  at with `grep`.
- The tutorial changes the machine: it installs packages, reserves
  hugepages, masks a systemd unit and replaces the nvme-stas settings. Use a
  test machine with four cores or more and 4 GiB of memory or more. Each
  `dnv_tgt` polls one core all the time, and the two take 2 GiB of memory as
  hugepages. The teardown at the end puts back most of it; what stays is
  named there.

## Prerequisites

The tools and libraries, on Ubuntu 24.04 or later, or Debian 13: nvme-cli
and nvme-stas for the host, the libraries `dnv_tgt` runs with, and Python,
which some checks below run. `--no-upgrade` installs what is missing and
upgrades nothing the machine already has:

<!-- test
timeout 900
-->
```
sudo apt-get install -y --no-upgrade nvme-cli nvme-stas libaio1t64 libssl3t64 zlib1g libzstd1 libkeyutils1 libnuma1 libuuid1 python3
```

On another distribution install the same: `nvme` from nvme-cli, nvme-stas
with its two daemons `stafd` and `stacd`, Python 3, and the libraries
libaio, OpenSSL 3, zlib, zstd, keyutils, libnuma and libuuid.
`ldd ./dnv_tgt` names every library `dnv_tgt` needs and shows the ones
missing. nvme-stas must be a 2.x version, the one dnv is tested with; 3.x is
untested with dnv:

<!-- test
has nvme-stas 2.
-->
```
sudo stafd --version
```

The host's kernel modules. The disk nodes and the controller node need
none: `dnv_tgt` serves NVMe/TCP itself. The host does: the kernel's
NVMe/TCP host connects to the volume. The last line must print `Y`: the
kernel's native NVMe multipath is what joins a host's paths into one device
and carries the ANA state.

<!-- test
out Y
-->
```
sudo modprobe -a nvme-tcp nvme-fabrics
cat /sys/module/nvme_core/parameters/multipath
```

A module loaded this way is gone after a reboot. A host of a real cluster
loads its modules at every boot from the file of `deploy/modules-load.d/`,
copied into `/etc/modules-load.d`. The operations doc says how in
[Give hosts the cdc addresses](operations.md#give-hosts-the-cdc-addresses).
This test machine goes without it.

One connector. nvme-cli installs a unit that connects to every subsystem a
discovery change announces. nvme-stas is the only connector in this
tutorial, so mask that unit:

```
sudo systemctl mask nvmf-connect@.service nvmf-connect.target
```

## Hugepages

`dnv_tgt` takes its memory from hugepages. These are pages of 2 MiB that the
kernel reserves for the programs that ask for them, and gives to nothing
else. Each `dnv_tgt` here takes 1024 MiB, so the two together take 1024
pages.

First the settings of the two `dnv_tgt` processes and of the machine. They
go in a folder `etc` of the working directory, in the form the units read
them from `/etc/dnv` on a node. Each role gets its start-up config, as
`deploy/dnv/` ships it. Each role also gets its core mask, its memory in
MiB, and `--no-pci`. The core mask names the cores that the role's reactors
poll. The role gets `--no-pci` since its disks are files and it takes no PCI
device. The machine gets the count of hugepages. The disk node role takes
core 1 and the controller node role core 0, as in
`deploy/dnv/dnv-tgt-dn.env` and `deploy/dnv/dnv-tgt-cn.env`. The memory is
below their defaults, which are sized for many more legs and volumes than
this tutorial makes.

```
mkdir -p etc
cp deploy/dnv/dnv-tgt-dn.json deploy/dnv/dnv-tgt-cn.json etc/
printf '%s\n' 'DNV_TGT_CPUMASK="0x2"' 'DNV_TGT_MEM_MB="1024"' 'DNV_TGT_PCI="--no-pci"' > etc/dnv-tgt-dn.env
printf '%s\n' 'DNV_TGT_CPUMASK="0x1"' 'DNV_TGT_MEM_MB="1024"' 'DNV_TGT_PCI="--no-pci"' > etc/dnv-tgt-cn.env
printf '%s\n' 'DNV_HUGEPAGES="1024"' 'DNV_PCIE_DRIVES=""' > etc/node.env
```

Then the hugepages. Note the count the machine has now; the teardown puts it
back. Then run the node preparation script of `deploy/` with the settings of
the file `node.env` in `etc`. This is how the unit `dnv-node-prep.service`
runs it at boot on a node. The script sets the count. When the kernel finds
too few free pages, the script drops the page cache, compacts memory and
tries again. With no drive in `DNV_PCIE_DRIVES` it binds no drive.

<!-- test
line 1024
-->
```
cat /sys/kernel/mm/hugepages/hugepages-2048kB/nr_hugepages > hugepages-before.txt
sudo bash -c 'set -a && . etc/node.env && exec bash deploy/dnv/dnv-node-prep.sh'
cat /sys/kernel/mm/hugepages/hugepages-2048kB/nr_hugepages
```

The script prints what it did: `hugepages: 0 -> 1024 x 2 MiB` on a machine
that had none. The last line prints `1024`. If the script says the kernel
found fewer free pages, free memory and run the second line again. The pages
stay reserved until the teardown gives them back, or until a reboot.

## Disks

Four sparse files of 10 GiB, one for each disk node. A sparse file takes
disk space only where something is written. A disk node writes only the
metadata of its store and what the pool writes on its sides. A disk node
agent opens its disk through its role's `dnv_tgt`: a file, a block device,
or an NVMe drive that `dnv_tgt` drives itself. A disk node of a real cluster
takes a whole disk.

```
truncate -s 10G dn0.img dn1.img dn2.img dn3.img
```

## Control plane

etcd, with the two request caps dnv needs and automatic compaction of its
history:

```
nohup ./etcd --name dnv --data-dir ./etcd-data \
  --listen-client-urls http://127.0.0.1:2379 --advertise-client-urls http://127.0.0.1:2379 \
  --listen-peer-urls http://127.0.0.1:2380 --initial-advertise-peer-urls http://127.0.0.1:2380 \
  --initial-cluster dnv=http://127.0.0.1:2380 \
  --max-txn-ops=2048 --max-request-bytes=33554432 --auto-compaction-retention=1h \
  > etcd.log 2>&1 & echo $! > etcd.pid
```

The gateway, the worker and the cdc. The worker waits a grace window after
it registers, so that workers starting together share the work without a
switch. For a worker that runs alone, the wait only delays, so the tutorial
shortens it.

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

The first prints `{"cluster_name":[],"page_token":""}`. If it says
UNAVAILABLE instead, the gateway is still starting, so run it again a second
later. The second prints `1` once the cdc has read etcd. If it prints `0`,
wait a moment and run it again. If it stays `0`, read `cdc.log`, where a cdc
that could not listen says so.

## Data plane

The two `dnv_tgt` processes. Each starts with its role's start-up config,
its RPC socket, and its core mask and memory from `etc/`. The RPC socket is
the socket its agents drive it through. Both processes run as root, and
`sudo -v` asks for your password once, so that the background starts below
need no prompt. Each socket lies in a folder of its own under `/run`, as the
unit makes it.

<!-- test
omit sudo -v
-->
```
sudo -v
sudo mkdir -p /run/dnv-tgt-dn /run/dnv-tgt-cn
sudo nohup ./dnv_tgt --json etc/dnv-tgt-dn.json -r /run/dnv-tgt-dn/tgt.sock -m 0x2 -s 1024 --no-pci \
  > tgt-dn.log 2>&1 & echo $! > tgt-dn.pid
sudo nohup ./dnv_tgt --json etc/dnv-tgt-cn.json -r /run/dnv-tgt-cn/tgt.sock -m 0x1 -s 1024 --no-pci \
  > tgt-cn.log 2>&1 & echo $! > tgt-cn.pid
```

Check: the node check. The agent program reads the machine as a disk node
and as a controller node, and reports what an agent needs, one line each.
The first lines are the settings in `etc/`, the hugepages against the two
roles' memory, the core mask, the running process's limit of locked memory
and the program. The next line is the running `dnv_tgt` of the role on its
socket, which must answer with the role's settings. Then come the queue
pairs its transport allows and, for a disk node, the disk's block size and
its write cache. The check starts no agent and changes nothing. `--etc-dir`
and `--tgt-binary` name this directory's settings and program; a node keeps
them in `/etc/dnv` and `/usr/local/bin`. The check of the disk node reads
one disk, and the other three are alike. A `dnv_tgt` needs some seconds to
start. Until it answers, the check fails on the line `dnv_tgt process`. So
repeat until the last line of both starts with `0 failures`.

<!-- test
wait 60
count 2 0 failures
-->
```
sudo ./dnv-agent check dn --etc-dir etc --tgt-binary ./dnv_tgt --disk "$(pwd)/dn0.img"
sudo ./dnv-agent check cn --etc-dir etc --tgt-binary ./dnv_tgt
```

Each must end with a line that starts with `0 failures`, with a count of
warnings after it. Fix any `FAIL` line by its `fix:` line before you go on.
A `WARN` line names something to look at that does not stop an agent;
[operations](operations.md#check-a-node-before-it-joins) says what each
means. The disk node's check warns on `disk write cache`: this tutorial's
disk is an image file, and the check does not read the device under a file.

To see what a `dnv_tgt` holds, this tutorial reads its RPC socket with a
short Python program: a release ships no client of that socket. The program
lists one `dnv_tgt`'s objects, one line each with its kind. It lists the
block devices, which SPDK calls bdevs, and the lvol stores. It lists the
NVMe-oF subsystems but the discovery subsystem, and the NVMe controllers
that the process holds as a host. A bdev goes by its name. An lvol's name as
a bdev is a uuid, so an lvol goes by its alias: its store's name and its
own, joined by a `/`. Every call the program makes is a read.

```
cat > tgt-list.py <<'EOF'
import json
import socket
import sys


def call(method):
    sock = socket.socket(socket.AF_UNIX)
    sock.connect(sys.argv[1])
    sock.sendall(json.dumps({"jsonrpc": "2.0", "id": 1, "method": method}).encode())
    data = b""
    while True:
        chunk = sock.recv(65536)
        if not chunk:
            sys.exit(method + ": the connection closed before an answer")
        data += chunk
        try:
            answer = json.loads(data)
            break
        except ValueError:
            pass
    sock.close()
    if "error" in answer:
        sys.exit(method + ": " + json.dumps(answer["error"]))
    return answer["result"]


for bdev in call("bdev_get_bdevs"):
    lvol = [alias for alias in bdev.get("aliases", []) if "/" in alias]
    print("bdev", (lvol or [bdev["name"]])[0])
for store in call("bdev_lvol_get_lvstores"):
    print("store", store["name"])
for subsystem in call("nvmf_get_subsystems"):
    if subsystem.get("subtype") != "Discovery":
        print("subsystem", subsystem["nqn"])
for controller in call("bdev_nvme_get_controllers"):
    print("controller", controller["name"])
EOF
```

Check: neither process holds anything yet; the agents make every object.

<!-- test
out
-->
```
sudo python3 tgt-list.py /run/dnv-tgt-dn/tgt.sock
sudo python3 tgt-list.py /run/dnv-tgt-cn/tgt.sock
```

Both print nothing.

## Agents

An agent keeps its local state under a directory of its own, which must
exist before it starts.

```
mkdir -p store-dn0 store-dn1 store-dn2 store-dn3 store-cn0
```

Four dn agents, each with its own gRPC address, NVMe/TCP port, store and
disk. Each drives the disk node role's `dnv_tgt` on its default socket,
`/run/dnv-tgt-dn/tgt.sock`, and opens its disk there as a file
(`--disk-kind aio`, the default):

```
sudo nohup ./dnv-agent dn --grpc-address 127.0.0.1:29900 \
  --tr-type tcp --adr-fam ipv4 --tr-addr 127.0.0.1 --tr-svc-id 4301 \
  --local-store ./store-dn0 --disk "$(pwd)/dn0.img" \
  > dn0.log 2>&1 & echo $! > dn0.pid
sudo nohup ./dnv-agent dn --grpc-address 127.0.0.1:29901 \
  --tr-type tcp --adr-fam ipv4 --tr-addr 127.0.0.1 --tr-svc-id 4302 \
  --local-store ./store-dn1 --disk "$(pwd)/dn1.img" \
  > dn1.log 2>&1 & echo $! > dn1.pid
sudo nohup ./dnv-agent dn --grpc-address 127.0.0.1:29902 \
  --tr-type tcp --adr-fam ipv4 --tr-addr 127.0.0.1 --tr-svc-id 4303 \
  --local-store ./store-dn2 --disk "$(pwd)/dn2.img" \
  > dn2.log 2>&1 & echo $! > dn2.pid
sudo nohup ./dnv-agent dn --grpc-address 127.0.0.1:29903 \
  --tr-type tcp --adr-fam ipv4 --tr-addr 127.0.0.1 --tr-svc-id 4304 \
  --local-store ./store-dn3 --disk "$(pwd)/dn3.img" \
  > dn3.log 2>&1 & echo $! > dn3.pid
```

The cn agent, on the controller node role's `dnv_tgt` at its default
socket, `/run/dnv-tgt-cn/tgt.sock`:

```
sudo nohup ./dnv-agent cn --grpc-address 127.0.0.1:29950 \
  --tr-type tcp --adr-fam ipv4 --tr-addr 127.0.0.1 --tr-svc-id 4420 \
  --local-store ./store-cn0 \
  > cn0.log 2>&1 & echo $! > cn0.pid
```

Check: five agents have started, a second after the starts. An agent first
logs "agent node versions", the version of the program and the kernel
release. It then logs "agent serving" as soon as it answers calls. It logs
"agent started" once it has found its role's `dnv_tgt` with the role's
settings and rebuilt the node from its local files. Until then it answers
the worker's check rounds with "starting". A new node has nothing to
rebuild, so the two lines come together here.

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
address of its agent, and the transport values repeat the agent's flags. The
gateway asks the agent for its size and for the host name of the machine at
once, so the agent must be running. A node created with no location takes
that host name as its location. On one machine all four disk nodes would
then be one location, and the pool below would be refused. Each disk node
therefore gets a location of its own, `dn0` to `dn3`. The two copies of each
group are then on two disks of this one machine, in one `dnv_tgt`, not on
two machines. The controller node keeps the host name as its location.
Placement reads the nodes' locations, never their host names. The new leg of
a repair or of a migration goes to a disk node that holds no leg of its
group. It also stays out of the locations of the group's legs while another
location has a disk node with room. On this machine such a new leg lands on
another of its four disk nodes, in the same `dnv_tgt`.

```
./dnvctl --gateway-address 127.0.0.1:29527 --cluster c0 dn create --addr 127.0.0.1:29900 --tr-addr 127.0.0.1 --tr-svc-id 4301 --location dn0
./dnvctl --gateway-address 127.0.0.1:29527 --cluster c0 dn create --addr 127.0.0.1:29901 --tr-addr 127.0.0.1 --tr-svc-id 4302 --location dn1
./dnvctl --gateway-address 127.0.0.1:29527 --cluster c0 dn create --addr 127.0.0.1:29902 --tr-addr 127.0.0.1 --tr-svc-id 4303 --location dn2
./dnvctl --gateway-address 127.0.0.1:29527 --cluster c0 dn create --addr 127.0.0.1:29903 --tr-addr 127.0.0.1 --tr-svc-id 4304 --location dn3
./dnvctl --gateway-address 127.0.0.1:29527 --cluster c0 cn create --addr 127.0.0.1:29950 --tr-addr 127.0.0.1 --tr-svc-id 4420
```

The controller node's create is refused too on a machine whose host name is
not a valid location, such as the kernel's `(none)`. Give the machine a
name, or pass a `--location` to that create as well
([the operations doc](operations.md#choose-a-nodes-location)).

The controller node's budget is the space of the pools whose cntlrs it may
hold. It is read at this create from the `--capacity` its cn agent was
started with. The tutorial leaves it unset, so the node takes the default,
the largest budget, 64 TiB. No call changes a budget afterwards, so a
deployment sets `--capacity` on every cn agent before its node's create.
Every cntlr of a pool, the primary and each standby, takes the size of all
the pool's groups from its controller node's budget. Each leg takes the size
of its own group from its disk node. So the space a cluster can give pools
is at most the smaller of two bounds. The first is the free space of its
disk nodes divided by the legs of a group. The second is its controller
nodes' budgets divided by the cntlrs of a pool.

Check: a disk node has nine extents. A disk node's store keeps its metadata
in the first extent of its disk, so a 10 GiB disk holds nine whole 1 GiB
extents for sides.

<!-- test
has "free_ext_cnt":"9"
has "total_ext_cnt":"9"
-->
```
./dnvctl --gateway-address 127.0.0.1:29527 --cluster c0 dn get --addr 127.0.0.1:29900 | grep -o '"[a-z_]*ext_cnt":"[0-9]*"'
```

It prints `"free_ext_cnt":"9"` and `"total_ext_cnt":"9"`.

Check: what the cluster can give a pool of two legs in each group, one cntlr
and one slice, the pool below. Four disk nodes of nine free extents, in four
locations, can hold 18 extents of groups with two legs each. The controller
node's budget holds 64 TiB, so the disks are the limit. The first data group
of such a pool is sure of nine extents, beside a metadata group of one
extent. A disk node counts once its agent has reported the store on its disk
to the worker. The worker then marks the node formatted, some seconds after
its create. Until all four count, the answer is
`"limit":"CAPACITY_LIMIT_DN_COUNT"` with nothing placeable, so repeat until
it shows the values below.

<!-- test
wait 60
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
report shows every row OK. A disk node has four rows: the disk, the store on
it, the NVMe/TCP listener and the agent's local files. The controller node
has two rows: the listener and the agent's local files. The worker reaches a
new node within a few seconds, and until then the count is 0. Repeat until
the counts are 4, 4, 4, 4 and 2.

<!-- test
wait 60
out 4
out 4
out 4
out 4
out 2
-->
```
./dnvctl --gateway-address 127.0.0.1:29527 --cluster c0 dn inspect --addr 127.0.0.1:29900 | grep -o RES_STATUS_OK | wc -l
./dnvctl --gateway-address 127.0.0.1:29527 --cluster c0 dn inspect --addr 127.0.0.1:29901 | grep -o RES_STATUS_OK | wc -l
./dnvctl --gateway-address 127.0.0.1:29527 --cluster c0 dn inspect --addr 127.0.0.1:29902 | grep -o RES_STATUS_OK | wc -l
./dnvctl --gateway-address 127.0.0.1:29527 --cluster c0 dn inspect --addr 127.0.0.1:29903 | grep -o RES_STATUS_OK | wc -l
./dnvctl --gateway-address 127.0.0.1:29527 --cluster c0 cn inspect --addr 127.0.0.1:29950 | grep -o RES_STATUS_OK | wc -l
```

## Storage pool

The pool has two legs in each group, the default, one slice and one cntlr.
Its first data group has two extents on each of its legs. The slice has room
to grow to 26 data groups; the default is four. The slice's metadata group
holds the metadata of the slice's store. It is sized at the create for the
data groups the slice may grow to, one extent here. The call that creates
the pool takes no size for it.

```
./dnvctl --gateway-address 127.0.0.1:29527 --cluster c0 --sp sp0 sp create --slice-cnt 1 --cntlr-cnt 1 --init-ext-cnt 2 --max-data-groups 26
```

What happens now: the worker sends each of the four disk nodes its side. A
disk node makes the side in its store, as an lvol of the side's extents, and
reports it ready. The worker then marks the side provisioned. The disk node
then exports the side over NVMe/TCP, in a subsystem of its own that lets in
the pool's primary alone. The controller node holds the pool's one cntlr, so
it is the primary. It connects to the four sides and builds a mirror over
the two legs of each group. It joins the slice's groups and makes the
slice's store, an lvol store, over them.

Check: four sides provisioned, one primary. The worker reaches the four
disk nodes in some seconds; repeat until the counts are 4 and 1.

<!-- test
wait 180
out 4
out 1
-->
```
./dnvctl --gateway-address 127.0.0.1:29527 --cluster c0 --sp sp0 sp get | grep -o '"provisioned":true' | wc -l
./dnvctl --gateway-address 127.0.0.1:29527 --cluster c0 --sp sp0 sp get | grep -o '"primary":true' | wc -l
```

Check: what the pool is made of in the data plane. The disk node role's
`dnv_tgt` holds each disk node's disk and store. Beside them it holds the
four sides, with `/d4-` in their names, and their four subsystems. The
controller node role's `dnv_tgt` holds four NVMe controllers, which are its
connections to the sides. It also holds the two mirrors and the slice's
store. Repeat until the counts show.

<!-- test
wait 60
count 4 /d4-
count 4 subsystem nqn.2024-01.io.dnv:5:
count 4 controller dnv-
-->
```
sudo python3 tgt-list.py /run/dnv-tgt-dn/tgt.sock
sudo python3 tgt-list.py /run/dnv-tgt-cn/tgt.sock
```

The pool holds about 2 GiB of real data space. The 50 GiB of the thin device
below are virtual: a block a host never wrote reads as zeros and takes no
space. When the slice's store passes half of its data space, the worker adds
a data group of the first one's size on its own; this is auto-grow. The
worker does so as long as two disk nodes have free extents and the slice
holds fewer data groups than it may grow to, 26 here. When no data group can
be added, a write to a new block fails. The gateway refuses a volume larger
than the pool can ever hold. The most a pool can ever hold is its slices,
times the data groups a slice may grow to, times one data group's data size.
At the default four data groups this pool would hold about 8 GiB, too little
for the 50 GiB volume. At 26 it holds about 51.8 GiB.

## Volume and export

The thin device:

```
./dnvctl --gateway-address 127.0.0.1:29527 --cluster c0 --sp sp0 td create --name td0 --size 53687091200
```

Check: the primary has created it, a thin lvol in the slice's store.
Repeat until it prints `"created":true`.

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

nvme-stas. Back up its three files and write the host identity. Point its
discovery daemon at the cdc with a persistent connection. Let its connector
connect every subsystem the cdc lists and disconnect only what it connected
itself.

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
Afterwards never restart stafd while stacd runs, and never start stacd while
stafd is down. The reason: stacd reads a stafd that stays away as an empty
discovery log. A reconfiguration is the pass in which stacd matches its
connections to the discovery log. A reload, a removed controller, a device
audit or one of its timers starts such a pass. With stafd away, the start of
stacd or its next reconfiguration drops every path stacd made, since
`disconnect-scope` above lets it disconnect what it connected. To restart
stafd, stop stacd first; it keeps its connections when it stops. Then
restart stafd. Then wait until `stafctl adlp -d` shows the cdc's address
with its `connected` field `True`, and the subsystem's NQN among the records
the cdc gave. Then start stacd.
[Restart nvme-stas](operations.md#restart-nvme-stas) gives the steps.

Check: the discovery daemon lists the cdc, and the connector holds a
connection to the subsystem. The connector connects only to what the cdc's
discovery log names. The two need a few seconds; repeat until each lists one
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

The list shows the volume, 53.69 GB, and nothing else of dnv. The
controller node's connections to the disk nodes' sides live inside its
`dnv_tgt`, not in the kernel. The link points at the volume's device, and
the size is `53687091200`.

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
nvme-stas. It keeps its connections when it stops, so disconnect them by
hand. The second disconnect takes every discovery connection of the machine,
the one stafd made among them.

```
sudo systemctl stop stacd stafd
sudo nvme disconnect -n nqn.2026-10.com.example:sp0-ss0
sudo nvme disconnect -n nqn.2014-08.org.nvmexpress.discovery
```

The objects, inner first: the namespace, the subsystem, the thin device,
then the pool. A pool delete returns at once. The worker then takes the pool
apart in the background; this is the drain. First it takes the cntlr off the
controller node. That node's agent then removes what it built for the pool:
the slice's store, the two mirrors and its four connections to the sides.
Then the worker frees the disk nodes' extents, and each disk node's agent
removes its side and the side's subsystem. The loop waits until the pool's
record is gone.

```
./dnvctl --gateway-address 127.0.0.1:29527 --cluster c0 --sp sp0 ns delete --nqn nqn.2026-10.com.example:sp0-ss0 --idx 1
./dnvctl --gateway-address 127.0.0.1:29527 --cluster c0 --sp sp0 ss delete --nqn nqn.2026-10.com.example:sp0-ss0
./dnvctl --gateway-address 127.0.0.1:29527 --cluster c0 --sp sp0 td delete --name td0
./dnvctl --gateway-address 127.0.0.1:29527 --cluster c0 --sp sp0 sp delete
while ./dnvctl --gateway-address 127.0.0.1:29527 --cluster c0 --sp sp0 sp get >/dev/null 2>&1; do sleep 1; done
```

A side can go while the controller node is still taking its objects down.
The controller node's agent then finishes on a later pass. The worker drives
such a pass as long as the controller node's record exists. So wait until
the data plane holds nothing of the pool before the nodes are deleted. The
controller node role's `dnv_tgt` must hold nothing at all, and the disk node
role's no side and no subsystem.

<!-- test
count 4 bdev dnv-
count 4 -dk
count 4 store dnv-
lacks /d4-
lacks subsystem
lacks controller
-->
```
while sudo python3 tgt-list.py /run/dnv-tgt-cn/tgt.sock | grep -q .; do sleep 1; done
while sudo python3 tgt-list.py /run/dnv-tgt-dn/tgt.sock | grep -q 'subsystem\|/d4-'; do sleep 1; done
sudo python3 tgt-list.py /run/dnv-tgt-cn/tgt.sock
sudo python3 tgt-list.py /run/dnv-tgt-dn/tgt.sock
```

The controller node role's `dnv_tgt` lists nothing. The disk node role's
lists the four disks, with `-dk` in their names, and the four stores on
them. Each disk node's agent keeps its disk and its store for as long as it
runs.

The nodes and the cluster. A node delete asks the node's agent to show that
the node is clean. It is refused until the agent's latest report shows that.
The report can come some seconds after the data plane is clean
([Remove a node](operations.md#remove-a-node)). So each delete runs again
until it passes, for 90 seconds at most:

```
for i in $(seq 90); do ./dnvctl --gateway-address 127.0.0.1:29527 --cluster c0 cn delete --addr 127.0.0.1:29950 && break; sleep 1; done
for a in 127.0.0.1:29900 127.0.0.1:29901 127.0.0.1:29902 127.0.0.1:29903; do
  for i in $(seq 90); do ./dnvctl --gateway-address 127.0.0.1:29527 --cluster c0 dn delete --addr $a && break; sleep 1; done
done
./dnvctl --gateway-address 127.0.0.1:29527 cluster delete --name c0
```

The programs: the agents first, then the control plane, then the two
`dnv_tgt` processes, which unload the disk nodes' stores as they stop. Each
loop waits until the processes of the pid files are gone. A program finishes
its current work before it exits, which can take some seconds.

```
sudo kill $(cat dn0.pid dn1.pid dn2.pid dn3.pid cn0.pid)
for f in dn0.pid dn1.pid dn2.pid dn3.pid cn0.pid; do while [ -e /proc/$(cat $f) ]; do sleep 1; done; done
kill $(cat cdc.pid worker.pid gateway.pid etcd.pid)
for f in cdc.pid worker.pid gateway.pid etcd.pid; do while [ -e /proc/$(cat $f) ]; do sleep 1; done; done
sudo kill $(cat tgt-dn.pid tgt-cn.pid)
for f in tgt-dn.pid tgt-cn.pid; do while [ -e /proc/$(cat $f) ]; do sleep 1; done; done
```

A `dnv_tgt` that stops removes its RPC socket, so the two folders of the
sockets are empty now. Remove them, and give the hugepages back: the count
the machine had before.

<!-- test
same-first-word
-->
```
sudo rmdir /run/dnv-tgt-dn /run/dnv-tgt-cn
sudo tee /sys/kernel/mm/hugepages/hugepages-2048kB/nr_hugepages < hugepages-before.txt >/dev/null
cat /sys/kernel/mm/hugepages/hugepages-2048kB/nr_hugepages hugepages-before.txt
```

It prints the same number twice.

The files:

```
sudo rm -rf store-dn0 store-dn1 store-dn2 store-dn3 store-cn0 etcd-data
rm -rf etc
rm -f dn0.img dn1.img dn2.img dn3.img sample.bin tgt-list.py hugepages-before.txt
rm -f etcd.log gateway.log worker.log cdc.log tgt-dn.log tgt-cn.log dn0.log dn1.log dn2.log dn3.log cn0.log
rm -f etcd.pid gateway.pid worker.pid cdc.pid tgt-dn.pid tgt-cn.pid dn0.pid dn1.pid dn2.pid dn3.pid cn0.pid
```

The unit and the nvme-stas files:

```
sudo systemctl unmask nvmf-connect@.service nvmf-connect.target
sudo mv /etc/stas/stafd.conf.dnv-bak /etc/stas/stafd.conf
sudo mv /etc/stas/stacd.conf.dnv-bak /etc/stas/stacd.conf
if test -f /etc/stas/sys.conf.dnv-bak; then sudo mv /etc/stas/sys.conf.dnv-bak /etc/stas/sys.conf; else sudo rm -f /etc/stas/sys.conf; fi
```

The machine is as it was, except for these things. The packages installed at
the start stay installed. The host's kernel modules stay loaded until a
reboot. The two nvme-stas daemons, `stafd` and `stacd`, stay stopped until
they are started again, by you or, if their units are enabled, at the next
boot.
