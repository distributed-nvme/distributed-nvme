# dnv under Kubernetes on one machine

This tutorial builds on [dnv on one machine](tutorial_all_in_one.md): the same dnv
system on one Linux machine, then a one-node Kubernetes on the same
machine with the dnv CSI driver, and it ends with a claim of 8 GiB mounted
in a pod. Every command is complete: copy it, paste it, run it. Nothing is
kept in shell variables. The words are those of [`core_glossary.md`](core_glossary.md);
the few Kubernetes words are explained where they first appear.

## What you build

One machine runs:

- the dnv of the all-in-one tutorial: the control plane, four disk nodes
  and one controller node, with one change: the gateway listens on every
  address of the machine, not only on 127.0.0.1, because a pod reaches
  the machine through its address;
- k3s, a small Kubernetes in one program: the one node is the API server
  and the kubelet, the program that runs pods, at once;
- the dnv CSI driver, `dnv-csi`: a CSI driver is what Kubernetes calls to
  make, attach and mount volumes. Its controller plugin runs as two
  copies, two pods, both on this one machine here, whose two helper
  programs each act in one copy at a time, and it talks to the gateway: a
  volume is one storage pool with one thin device, one subsystem and one
  namespace, and attaching it to a node puts the node's host NQN in the
  subsystem's allowed hosts. Its node plugin runs in one pod per node, on
  the machine's own network: it asks the cdc where the subsystem is,
  connects, formats and mounts;
- a storage class, the Kubernetes object that names the driver and the
  cluster, the redundancy and the cntlr count a volume gets;
- a claim (a persistent volume claim), the request for a volume of a size
  from a class, and a pod, the smallest thing Kubernetes runs, which mounts
  the claim at `/data`;
- a network policy, a Kubernetes record that limits the connections of the
  pods of one Kubernetes namespace, a named group of Kubernetes records
  such as pods, not an NVMe namespace: it keeps the pods of the Kubernetes
  namespace `default`, where the demo pod runs, off every address of the
  machine, so that they cannot reach dnv's ports.

The fixed names:

| what | value |
|---|---|
| Kubernetes namespace of the driver | `dnv-csi` |
| storage class | `dnv`, cluster `c0`, RAID1, one cntlr |
| claim | `demo`, 8 GiB |
| pod | `demo`, image `busybox:1.37.0` |
| storage pool and thin device | the name Kubernetes gives the volume, `pvc-` and a uuid |
| subsystem | `nqn.2024-01.io.dnv.csi:` and that name |
| host NQN and host id | the machine's `/etc/nvme/hostnqn` and `/etc/nvme/hostid` |

How the commands are written:

- All commands run in one terminal, in the directory of the all-in-one
  tutorial, the one that holds the binaries ([Get dnv](introduction.md#get-dnv)
  says where they come from). Before you start, make sure that directory
  holds `dnv-csi` and the `deploy/` directory, which holds the image recipe
  and the driver's manifests: the unpacked folder of a release after 0.1 has both
  already; a build has them in its `bin/` and in the repository's
  `deploy/`, so copy them from there. 0.1 cannot run this tutorial
  ([Get dnv](introduction.md#get-dnv)).
- Every Kubernetes command runs as `sudo k3s kubectl`: k3s keeps its
  credentials readable by root alone. Commands that touch the kernel run
  with `sudo`. The control plane and `dnvctl` run as you.
- The tutorial changes the machine: it installs k3s and docker besides
  what the all-in-one tutorial installs, and it starts Kubernetes pods that
  mount volumes. Use a test machine with 4 GiB of memory or more: the
  stack, k3s, the driver and the pod together stayed under 2 GiB on the
  machine this tutorial was checked on. The teardown at the end puts back
  most of it; what stays is named there.

## Prerequisites

The dnv system. Run the all-in-one tutorial's sections Prerequisites,
Disks, Control plane, Agents and Cluster and nodes, with one change: in
Control plane, start the gateway with this command in place of the one
written there, so that it listens on every address of the machine. Every
`dnvctl` command stays as written, since 127.0.0.1 is one of those
addresses. This bind is a demo: the gateway checks no caller, so bound to
every address it is open to every pod and to the LAN. A deployment binds
the gateway to one address on the back network, the network of dnv's own
traffic, which hosts do not reach; the machines that run the controller
plugin get an address there, as the one that runs `dnvctl` does, and a
firewall keeps the hosts off ([The networks](operations.md#the-networks)
gives the layout and the firewall). A firewall on a dnv machine cannot
single out the controller plugin's pod among the other pods of the
cluster: only a network policy that the cluster's network software
enforces can keep the other pods off, as the section [Keep other pods off
dnv](#keep-other-pods-off-dnv) below does for one Kubernetes namespace.

<!-- test
replaces nohup ./dnv-gateway
-->
```
nohup ./dnv-gateway --grpc-address 0.0.0.0:29527 --etcd-endpoints 127.0.0.1:2379 \
  > gateway.log 2>&1 & echo $! > gateway.pid
```

nvme-stas, which the all-in-one tutorial installs, is not used here: the
node plugin is the connector. Its two daemons stay idle, since nothing
points them at the cdc. The mask of nvme-cli's connector unit from the
all-in-one tutorial's Prerequisites holds here too, for the same reason: one
connector.

The machine's identity as an NVMe host. The node plugin reads it from the
two files below and refuses to start without them; nvme-cli's package
usually writes them at install, so the two commands create a file only
when it is missing or empty.

<!-- test
has nqn.2014-08.org.nvmexpress:uuid:
-->
```
sudo mkdir -p /etc/nvme
test -s /etc/nvme/hostnqn || sudo nvme gen-hostnqn | sudo tee /etc/nvme/hostnqn
test -s /etc/nvme/hostid || uuidgen | sudo tee /etc/nvme/hostid
cat /etc/nvme/hostnqn /etc/nvme/hostid
```

The first line printed is the host NQN, `nqn.2014-08.org.nvmexpress:uuid:`
and a uuid; the second is the host id, a uuid. In a cluster of several
machines each machine needs a host NQN and a host id of its own. Machines
made from one image share the files nvme-cli's package wrote, and two
machines with one host NQN defeat the driver's detach, the step that
takes a machine off a volume's list of hosts ([the scope
page](scope.md#54-hosts-and-the-kubernetes-driver)). On each such
machine, before the driver runs there, write both files anew:
`sudo nvme gen-hostnqn | sudo tee /etc/nvme/hostnqn` and
`uuidgen | sudo tee /etc/nvme/hostid`. `sudo k3s kubectl get csinodes -o
yaml` prints each machine's node id, which is its host NQN: two machines
with one id share a host NQN.

docker, to build the driver's image:

<!-- test
timeout 900
-->
```
sudo apt-get install -y docker.io
```

k3s, pinned to the release the project's suite runs, without the three
parts this tutorial does not use: the ingress, the load balancer and the
metrics server. The install script writes the `k3s` binary and starts the
`k3s` service.

<!-- test
skip the lab's own k3s serves here, since a second k3s cannot run beside it
-->
```
curl -sfL https://get.k3s.io | INSTALL_K3S_VERSION=v1.37.1+k3s1 sh -s - server --disable traefik --disable servicelb --disable metrics-server
```

Check: the one node is Ready. The server needs some seconds after the
install; repeat until the line says `Ready`.

<!-- test
wait 120
word Ready
lacks NotReady
has v1.37.1+k3s1
-->
```
sudo k3s kubectl get nodes
```

It prints one line with the machine's hostname, `Ready`, the role
`control-plane` and the version `v1.37.1+k3s1`.

## The image

The image holds the one binary and the tools the node plugin runs on the
node: nvme-cli, the mount tools, blkid and the two filesystem makers. The
build's context is a directory with the binary alone, so that nothing else
of the working directory, the disk files among it, is sent to the build.
The image takes the name the manifests in `deploy/` give it, `dnv-csi:`
and a version: a release's own version in a release's folder, `0.1.0` in
the repository's copy. The commands read the name from
`deploy/controller.yaml`. k3s pulls nothing it already has, so the image
goes straight into its image store.

<!-- test
timeout 900
-->
```
mkdir -p image && cp dnv-csi image/
sudo docker build -t "$(awk '/image: dnv-csi:/ {print $2; exit}' deploy/controller.yaml)" -f deploy/Dockerfile image
sudo docker save "$(awk '/image: dnv-csi:/ {print $2; exit}' deploy/controller.yaml)" | sudo k3s ctr images import -
```

Check: the image is in the store.

<!-- test
has docker.io/library/dnv-csi:
count 1 dnv-csi
-->
```
sudo k3s ctr images ls -q | grep dnv-csi
```

It prints `docker.io/library/dnv-csi:` and the version that
`deploy/controller.yaml` names.

## The driver

The driver's manifests, the `.yaml` files at the top of `deploy/`, are
applied as they are, except three: the config map, which carries the
addresses the two plugins need, the storage class, and the network
policy, which the section [Keep other pods off
dnv](#keep-other-pods-off-dnv) fills in. The controller plugin runs on the
pod network, where 127.0.0.1 is the pod itself, so it reaches the gateway
through the machine's address; the node plugin runs on the machine's
network, so it reaches the cdc at 127.0.0.1, where the all-in-one tutorial
started it. The command below reads the machine's address off its default
route.

<!-- test
run
-->
```
sudo k3s kubectl apply -f deploy/namespace.yaml -f deploy/csidriver.yaml -f deploy/controller-serviceaccount.yaml -f deploy/node-serviceaccount.yaml -f deploy/controller-clusterrole.yaml -f deploy/controller-clusterrolebinding.yaml -f deploy/controller-role.yaml -f deploy/controller-rolebinding.yaml
sed "s/192.0.2.10:29527/$(ip -4 route get 1.1.1.1 | sed -n 's/.* src \([0-9.]*\).*/\1/p'):29527/; s/198.51.100.10:8009/127.0.0.1:8009/" deploy/config.yaml | sudo k3s kubectl apply -f -
sudo k3s kubectl apply -f deploy/controller.yaml -f deploy/node.yaml
```

Check: the config map carries the two addresses.

<!-- test
has {"cdcAddresses":"127.0.0.1:8009","gatewayAddress":"
has :29527"}
-->
```
sudo k3s kubectl -n dnv-csi get configmap dnv-csi-config -o jsonpath='{.data}{"\n"}'
```

It prints `{"cdcAddresses":"127.0.0.1:8009","gatewayAddress":"` and the
machine's address with `:29527"}`.

The storage class. The example names the cluster `default` and two cntlrs;
this machine's cluster is `c0` and has one controller node, so the class
asks for one cntlr. On a cluster of two controller nodes or more, give
every class two cntlrs, as the example does, or leave `cntlrs` out for the
gateway's default of two: a volume with one cntlr can lose its path when
the worker replaces that cntlr ([A one-cntlr Kubernetes volume after a
cntlr replacement](operations.md#a-one-cntlr-kubernetes-volume-after-a-cntlr-replacement)).
A class can ask for more, up to four, but never for more cntlrs than the
cluster has controller nodes: each cntlr of a volume needs a controller
node of its own, so the gateway refuses every volume of such a class, and
its claims stay `Pending`.

<!-- test
run
-->
```
sed 's/cluster: default/cluster: c0/; s/cntlrs: "2"/cntlrs: "1"/' deploy/storageclass.yaml | sudo k3s kubectl apply -f -
```

Check: the two plugins run, the controller plugin as two copies. k3s pulls
the sidecar images, the small programs that run beside each plugin and talk
to Kubernetes for it, which takes a minute the first time; the two commands
wait for it.

<!-- test
timeout 660
wait 120
has successfully rolled out
-->
```
sudo k3s kubectl -n dnv-csi rollout status deploy/dnv-csi-controller --timeout=300s
sudo k3s kubectl -n dnv-csi rollout status ds/dnv-csi-node --timeout=300s
sudo k3s kubectl -n dnv-csi logs deploy/dnv-csi-controller -c dnv-csi | grep -c '"csi controller serving"'
sudo k3s kubectl -n dnv-csi logs ds/dnv-csi-node -c dnv-csi | grep -c '"csi node serving"'
```

The first two end with `successfully rolled out`, the last two print `1`.

Check: the two copies of the controller plugin share the work through two
leases. Its two sidecars that act on volumes, the provisioner and the
attacher, each act in one copy at a time: the copy that holds that sidecar's
lease, a Kubernetes record that the copy renews every few seconds and that
the other copy takes when the first stops. Here both copies run on the one
machine.

<!-- test
wait 60
count 2 4/4
count 2 Running
count 2 csi-dnv-io
has external-attacher-leader-csi-dnv-io
-->
```
sudo k3s kubectl -n dnv-csi get pods -l app=dnv-csi-controller
sudo k3s kubectl -n dnv-csi get lease
```

The first prints two pods, `4/4` and `Running`; the second prints the two
leases, `csi-dnv-io` and `external-attacher-leader-csi-dnv-io`, each held by
one of those pods.

Check: Kubernetes knows the free space of the class. The provisioner
sidecar asks the controller plugin, which asks the gateway what the cluster
can give a pool of the class: RAID1, one cntlr and one slice, the answer
`dnvctl cluster get-capacity --name c0 --leg-cnt 2 --cntlr-cnt 1
--slice-cnt 1` prints. The first answer comes within a minute of the
start, so repeat until a row shows.

<!-- test
wait 120
has dnv
has 18Gi
-->
```
sudo k3s kubectl get csistoragecapacities -A -o custom-columns=CLASS:.storageClassName,CAPACITY:.capacity,LARGEST:.maximumVolumeSize
```

It prints one row: the class `dnv`, a capacity of `18Gi` and a largest
volume of `18Gi`. The four disk nodes hold 36 free extents of 1 GiB, and
RAID1 writes every byte twice, so 18 GiB is free now, the gateway's
`placeable_bytes`; the controller node's budget, 64 TiB, is far from the
limit. The largest volume Kubernetes is told of is eight times the
gateway's `largest_init_ext_cnt`, the nine extents a first data group is
sure of, capped at the free space. Both are free space, not a
promise: nothing is held for a volume, and a create can build a larger
claim too, since a volume takes only one extent for its metadata and an
eighth of its size for data at the start.

## Keep other pods off dnv

The gateway listens on every address of this machine and checks no caller,
and every pod of the cluster reaches the machine's addresses: the one on
its network, and the addresses of the bridges that k3s and docker made,
on which a program bound to every address answers too. The example network
policy of the driver keeps the pods of one Kubernetes namespace off every
address it lists, and lets them reach the API server of Kubernetes, which
runs on this machine too. k3s's own policy controller enforces it; a cluster
whose network software enforces no policy gets no effect from it. The
driver's own Kubernetes namespace takes no copy: its pods must reach dnv,
the controller plugin the gateway and the node plugin the cdc, and the node
plugin runs on the machine's own network, which no policy holds. Since this
machine is also the Kubernetes node, the policy keeps the pods of `default`
off the machine's own services too, such as the kubelet; so put no copy in
a Kubernetes namespace of Kubernetes' own, such as `kube-system`, whose pods
need them.

The policy for the Kubernetes namespace `default`, with every address of
the machine in its list. The first command writes the list to a file, the
second puts it and the machine's address into the example and applies it:

<!-- test
run
-->
```
ip -4 -o addr show scope global | awk '{split($4, a, "/"); print "              - " a[1] "/32"}' > dnv-addrs.txt
sed -e '/192.0.2.10\/32 # every address/{r dnv-addrs.txt' -e 'd}' -e "s|192.0.2.10/32 # the API server.*|$(ip -4 route get 1.1.1.1 | sed -n 's/.* src \([0-9.]*\).*/\1/p')/32|" deploy/networkpolicy.yaml | sudo k3s kubectl apply -n default -f -
```

Check: the policy lists the machine's addresses.

<!-- test
has /32
-->
```
sudo k3s kubectl -n default get networkpolicy dnv-keep-off -o jsonpath='{.spec.egress[0].to[0].ipBlock.except}{"\n"}'
```

It prints each address of `ip -4 -o addr show scope global`, with `/32`.

Check: a pod in `default` cannot reach the gateway at any of the machine's
addresses, and a pod in a Kubernetes namespace without the policy can.
Each command starts a pod of the driver's image that tries the gateway's
port on every address of the machine and prints one line per address; the
policy holds for a new pod about a second after it starts, so the pod
waits two seconds first.

<!-- test
has closed
lacks open
-->
```
sudo k3s kubectl run probe -n default --rm -i --restart=Never --image=$(awk '/image: dnv-csi:/ {print $2; exit}' deploy/controller.yaml) --image-pull-policy=Never --command -- bash -c 'sleep 2; for a in "$@"; do timeout 3 bash -c "</dev/tcp/$a/29527" 2>/dev/null && echo "$a open" || echo "$a closed"; done' probe $(ip -4 -o addr show scope global | awk '{split($4, a, "/"); print a[1]}')
```

It prints `closed` for every address. Kubernetes prints two notes about the
session before the lines, and a line that the pod was deleted after them.

<!-- test
has open
lacks closed
-->
```
sudo k3s kubectl create namespace policy-check
sudo k3s kubectl run probe -n policy-check --rm -i --restart=Never --image=$(awk '/image: dnv-csi:/ {print $2; exit}' deploy/controller.yaml) --image-pull-policy=Never --command -- bash -c 'sleep 2; for a in "$@"; do timeout 3 bash -c "</dev/tcp/$a/29527" 2>/dev/null && echo "$a open" || echo "$a closed"; done' probe $(ip -4 -o addr show scope global | awk '{split($4, a, "/"); print a[1]}')
sudo k3s kubectl delete namespace policy-check
```

It prints `open` for every address, with the same notes around the lines.
The demo pod below runs in `default` under the policy:
its volume needs no connection of its own, since the node plugin connects the
machine.

## A volume

The claim:

<!-- test
run
-->
```
sudo k3s kubectl apply -f - <<'EOF'
apiVersion: v1
kind: PersistentVolumeClaim
metadata:
  name: demo
spec:
  accessModes: [ReadWriteOnce]
  storageClassName: dnv
  resources:
    requests:
      storage: 8Gi
EOF
```

What happens now: the provisioner sidecar asks the controller plugin for a
volume of 8 GiB. The plugin creates, in the cluster `c0`, a storage pool
named after the volume, RAID1 with one slice and one cntlr, with a meta
group of one extent and a data group of one extent: one eighth of 8 GiB,
rounded up to whole extents. In it a thin device of 8 GiB, a subsystem with no
allowed host yet, and a namespace over the thin device. The worker then
provisions the pool as in the all-in-one tutorial. The volume is thin: it
reserves one extent for its metadata and an eighth of its size for data, and
auto-grow adds a data group of one extent each time the pool's data use passes
half of its data space, until the data groups cover the volume, and a meta
group each time the pool's metadata use passes half of its metadata space. So
the volumes of a cluster can be larger, together, than its free space. When a
pool needs another data group and the disk nodes have no room left for it, the
writes in the pod stall and then fail, as for any full pool.

Check: the claim is bound, the pool exists, the worker has provisioned its
four sides, and the pool has one primary, which the call that created the
pool chose.
Zeroing the meta sides takes some seconds; repeat the third command until
it prints 4. The fourth prints 1 from the start.

<!-- test
wait 120
has Bound
has "sp_name":["pvc-
line 4
line 1
-->
```
sudo k3s kubectl get pvc demo
./dnvctl --gateway-address 127.0.0.1:29527 --cluster c0 sp list
./dnvctl --gateway-address 127.0.0.1:29527 --cluster c0 --sp $(sudo k3s kubectl get pvc demo -o jsonpath='{.spec.volumeName}') sp get | grep -o '"provisioned":true' | wc -l
./dnvctl --gateway-address 127.0.0.1:29527 --cluster c0 --sp $(sudo k3s kubectl get pvc demo -o jsonpath='{.spec.volumeName}') sp get | grep -o '"primary":true' | wc -l
```

The first prints the claim as `Bound` to a volume named `pvc-` and a uuid,
`8Gi`, class `dnv`. The second prints `{"page_token":"","sp_name":["pvc-`
and that uuid `"]}`: the volume's name is the pool's name.

## A pod

The pod mounts the claim at `/data` and sleeps, so that the commands below
can run in it:

<!-- test
run
-->
```
sudo k3s kubectl apply -f - <<'EOF'
apiVersion: v1
kind: Pod
metadata:
  name: demo
spec:
  containers:
    - name: app
      image: busybox:1.37.0
      command: ["sh", "-c", "sleep 1000000"]
      volumeMounts:
        - name: vol
          mountPath: /data
  volumes:
    - name: vol
      persistentVolumeClaim:
        claimName: demo
EOF
```

What happens now: the attacher sidecar asks the controller plugin to attach
the volume to the node, and the plugin puts the node's host NQN in the
subsystem's allowed hosts. The kubelet then asks the node plugin to stage
the volume: the plugin connects to the cdc, reads in its discovery log
that the controller node at 127.0.0.1 port 4420 exports the subsystem,
connects to it as the machine's host, waits for the volume's device,
formats it with ext4, since the driver made it for a filesystem, blkid
finds nothing on it and its first MiB reads as zeros, mounts it under the
kubelet's
directory and bind-mounts it into the pod. The plugin keeps its discovery
connection and follows the log while the volume is staged, so that a
failover would move its path.

Check: the pod runs. The first run pulls the busybox image; the wait
covers it.

<!-- test
timeout 360
-->
```
sudo k3s kubectl wait --for=condition=Ready pod/demo --timeout=300s
```

Check: the volume is a device of 8 GiB on this machine, mounted twice,
and the pod sees it at `/data`. The namespace uuid, which names the
device, is among the volume's attributes in Kubernetes.

<!-- test
has 8.59
line 8589934592
line 2
has /data
-->
```
sudo nvme list
sudo blockdev --getsize64 /dev/disk/by-id/nvme-uuid.$(sudo k3s kubectl get pv -o jsonpath='{.items[0].spec.csi.volumeAttributes.uuid}')
grep -c 'csi.dnv.io\|kubernetes.io~csi' /proc/mounts
sudo k3s kubectl exec demo -- df /data
```

The list shows the volume, 8.59 GB, and four small namespaces beside it:
the controller node's own connections to the disk nodes' sides, which live
on this kernel too. The size is `8589934592`. The count is `2`: the
plugin's own mount and the bind mount into the pod. `df` shows `/data` on
the volume's device.

Check: IO goes through the whole stack. Write 4 MiB of random bytes in the
pod and keep their sum, drop the machine's page cache so that the read goes
to the device, and read them back.

<!-- test
same-first-word
save sum
-->
```
sudo k3s kubectl exec demo -- sh -c 'dd if=/dev/urandom of=/data/sample bs=1M count=4 conv=fsync && sha256sum /data/sample'
sync; echo 3 | sudo tee /proc/sys/vm/drop_caches >/dev/null
sudo k3s kubectl exec demo -- sha256sum /data/sample
```

The two sums are the same.

Check: the data outlives the pod. Deleting the pod unmounts the volume,
drops the node's path and its discovery connection, since nothing is
staged any more, and takes the node out of the subsystem's allowed hosts;
a new pod attaches and stages it again, and finds the filesystem it
carries.

The detach, the step that takes the node out of the allowed hosts, then
waits for the controller node. Where the cn agent logged no warning "agent
host cut disabled" when it started and the kernel lets it end a host's
connection, it ends the connection of every host that is not allowed any
more at its next converge, and the detach returns once it has. An attach of
the volume to another machine waits for the same end before it lets that
machine in, even when Kubernetes asks for it before the detach has returned,
as it can for a machine it has lost: so a lost machine that still reaches
the controller node cannot write on beside the machine the volume moves to.
A connection that shows only after that converge has looked is the
exception: the converge that the attach's write brings lets the other
machine in and ends that connection right after, and with no attach a later
check round finds it and ends it ([the scope
page](scope.md#54-hosts-and-the-kubernetes-driver)). This tutorial's cn
agent runs with `--ignore-host-disconnection`, so that it starts on a kernel
that cannot end a connection, as Ubuntu's cannot. It then logs that warning,
and the detach and the attach wait only for the cn agent's next report and
end no connection: it is the node plugin's drop of the path that ends this
machine's connection, and a machine that runs no node plugin any more would
keep its connection.

<!-- test
timeout 900
same sum
-->
```
sudo k3s kubectl delete pod demo
while sudo nvme list-subsys 2>/dev/null | grep -q io.dnv.csi; do sleep 1; done
sudo nvme list-subsys
sudo k3s kubectl apply -f - <<'EOF'
apiVersion: v1
kind: Pod
metadata:
  name: demo
spec:
  containers:
    - name: app
      image: busybox:1.37.0
      command: ["sh", "-c", "sleep 1000000"]
      volumeMounts:
        - name: vol
          mountPath: /data
  volumes:
    - name: vol
      persistentVolumeClaim:
        claimName: demo
EOF
sudo k3s kubectl wait --for=condition=Ready pod/demo --timeout=300s
sudo k3s kubectl exec demo -- sha256sum /data/sample
```

`nvme list-subsys` shows the controller node's four connections to the
sides and nothing of the volume. The sum is the same as before.

## Delete

The pod, then the claim. Deleting a claim of a class whose reclaim policy
is Delete asks the controller plugin to delete the volume: it removes the
namespace, the subsystem and the thin device, and deletes the pool, which
the worker takes apart in the background (the drain). The loop waits until
the pool's record is gone.

<!-- test
run
-->
```
sudo k3s kubectl delete pod demo
sudo k3s kubectl delete pvc demo
while ./dnvctl --gateway-address 127.0.0.1:29527 --cluster c0 sp list | grep -q pvc-; do sleep 1; done
```

Check: Kubernetes holds no volume, and the kernel holds nothing of the
pool. The loops wait for the controller node's agent and the disk nodes'
agents to finish.

<!-- test
lacks pvc-
lacks : active
lacks : inactive
-->
```
sudo k3s kubectl get pv
while sudo dmsetup ls | grep -q dnv-; do sleep 1; done
while sudo nvme list-subsys 2>/dev/null | grep -q dnv; do sleep 1; done
cat /proc/mdstat
```

The first prints `No resources found`; `/proc/mdstat` lists no array.

## Teardown

In the order a holder goes before what it holds. The driver's pods first,
which stop with nothing staged, then k3s as a whole: its uninstall script
stops the service and removes its program, its containers and most of its
state.
Then the image, its build directory and the policy's address list.

<!-- test
omit sudo /usr/local/bin/k3s-uninstall.sh
-->
```
sudo k3s kubectl -n default delete networkpolicy dnv-keep-off
sudo k3s kubectl delete -f deploy/node.yaml -f deploy/controller.yaml
sudo /usr/local/bin/k3s-uninstall.sh
sudo docker image rm "$(awk '/image: dnv-csi:/ {print $2; exit}' deploy/controller.yaml)" ubuntu:26.04
rm -rf image dnv-addrs.txt
```

The nodes and the cluster. A node delete asks the node's agent to show
that the node is clean, and is refused until the agent's latest report
shows it, which can come some seconds after the kernel is clean, or about
30 seconds later on a disk node whose agent waits for an NVMe-oF export
to age ([Remove a node](operations.md#remove-a-node)). So each delete
runs again until it passes, for 90 seconds at most:

<!-- test
run
-->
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

<!-- test
run
-->
```
sudo kill $(cat dn0.pid dn1.pid dn2.pid dn3.pid cn0.pid)
for f in dn0.pid dn1.pid dn2.pid dn3.pid cn0.pid; do while [ -e /proc/$(cat $f) ]; do sleep 1; done; done
kill $(cat cdc.pid worker.pid gateway.pid etcd.pid)
for f in cdc.pid worker.pid gateway.pid etcd.pid; do while [ -e /proc/$(cat $f) ]; do sleep 1; done; done
```

The nvmet ports the agents built outlive them, and so do the two host
entries, the machine's own and the controller node's. Each port's two ANA
groups go before the port:

<!-- test
run
-->
```
for p in 1 2 3 4 5; do sudo rmdir /sys/kernel/config/nvmet/ports/$p/ana_groups/3 /sys/kernel/config/nvmet/ports/$p/ana_groups/2 /sys/kernel/config/nvmet/ports/$p; done
sudo rmdir /sys/kernel/config/nvmet/hosts/$(cat /etc/nvme/hostnqn) /sys/kernel/config/nvmet/hosts/nqn.2024-01.io.dnv:1:*
```

The loop devices and the files:

<!-- test
run
-->
```
for f in dn0.img dn1.img dn2.img dn3.img; do sudo losetup -d $(sudo losetup -j $f | cut -d: -f1); done
sudo rm -rf store-dn0 store-dn1 store-dn2 store-dn3 store-cn0 etcd-data
rm -f dn0.img dn1.img dn2.img dn3.img
rm -f etcd.log gateway.log worker.log cdc.log dn0.log dn1.log dn2.log dn3.log cn0.log
rm -f etcd.pid gateway.pid worker.pid cdc.pid dn0.pid dn1.pid dn2.pid dn3.pid cn0.pid
```

The udev rules and the unit. The nvme-stas files were not changed here, so
there is nothing to put back.

<!-- test
run
-->
```
sudo rm -f /etc/udev/rules.d/58-dnv-dm.rules /etc/udev/rules.d/63-dnv-md.rules /etc/udev/rules.d/63-zz-dnv-md-array.rules
sudo udevadm control --reload
sudo systemctl unmask nvmf-connect@.service nvmf-connect.target
```

The machine is as it was, except for the packages installed at the start,
docker among them; the two identity files under `/etc/nvme`, which are the
machine's and stay; the kernel modules, which stay loaded until a reboot; the
configfs mount, if the all-in-one tutorial's mount step made one: on Ubuntu,
systemd mounts configfs at boot and that step then does nothing; the
directories `/run/dnv-thin-dump`, which the controller node's agent made
for `thin_dump`, and `/run/dnv`, with the agent's write cache file in it
and the loop device over that file, which both go at a reboot; and some of
what k3s's uninstall script leaves,
such as its node password under `/etc/rancher/node` and the logs of the pods it
stopped under `/var/log/pods` and `/var/log/containers`.
