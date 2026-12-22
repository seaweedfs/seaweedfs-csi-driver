# Container Storage Interface (CSI) for SeaweedFS

[![Docker Pulls](https://img.shields.io/docker/pulls/chrislusf/seaweedfs-csi-driver.svg?maxAge=4800)](https://hub.docker.com/r/chrislusf/seaweedfs-csi-driver/)
[![Artifact Hub](https://img.shields.io/endpoint?url=https://artifacthub.io/badge/repository/seaweedfs-csi-driver)](https://artifacthub.io/packages/search?repo=seaweedfs-csi-driver)

[Container storage interface](https://kubernetes-csi.github.io/docs/) is an [industry standard](https://github.com/container-storage-interface/spec/blob/master/spec.md) that enables storage vendors to develop a plugin once and have it work across a number of container orchestration systems.

[SeaweedFS](https://github.com/seaweedfs/seaweedfs) is a simple and highly scalable distributed file system, to store and serve billions of files fast!

<br>

- [Deployment](#deployment)
  - [Kubernetes (kubectl)](#kubernetes-kubectl)
  - [Kubernetes (helm)](#kubernetes-helm)
- [Update (Safe rollout)](#update-safe-rollout)
- [Testing](#testing)
- [Static and dynamic provisioning](#static-and-dynamic-provisioning)
- [DataLocality](#datalocality)
- [Node topology](#node-topology)
- [License](#license)
- [Code of conduct](#code-of-conduct)

<br>

# Deployment
## Kubernetes (kubectl)
### Prerequisites:
* Already have a working Kubernetes cluster (includes `kubectl`)
* Already have a working SeaweedFS cluster

### Install

#### Helm

1. Add the helm repo;

```sh
helm repo add seaweedfs-csi-driver https://seaweedfs.github.io/seaweedfs-csi-driver/helm
```

2. Check versions by `helm repo update seaweedfs-csi-driver` and `helm search repo seaweedfs-csi-driver`

#### Source

1. Clone this repository 
```sh
git clone https://github.com/seaweedfs/seaweedfs-csi-driver.git
```

2. Adjust your SeaweedFS Filer address via variable SEAWEEDFS_FILER in `deploy/kubernetes/seaweedfs-csi.yaml` (2 places)

3. Apply the container storage interface for SeaweedFS for your cluster.  Use the '-pre-1.17' version for any cluster pre kubernetes version 1.17.

### To generate an up to date manifest from the helm chart, do:

```
$ helm template seaweedfs ./deploy/helm/seaweedfs-csi-driver > deploy/kubernetes/seaweedfs-csi.yaml
```
Check the kubelet root directory ,Execute the following command
```
ps -ef | grep kubelet | grep root-dir
```
If the result returned from the previous check command is not empty, the root directory (eg:--root-dir=/data/k8s/kubelet/data) representing the kubelet is not the default value (/var/lib/kubelet), so you need to update the kubelet root-dir in the CSI driven deployment file and deploy:
```
sed 's+/var/lib/kubelet+/data/k8s/kubelet/data+g'  deploy/kubernetes/seaweedfs-csi.yaml | kubectl apply -f - 
```
If the result returned by the previous check command is null, you can directly deploy it without modifying the configuration:
```
$ kubectl apply -f deploy/kubernetes/seaweedfs-csi.yaml
```
4. Ensure all the containers are ready and running
```
$ kubectl get po -n kube-system
```

### TLS Support
The provided static manifest `deploy/kubernetes/seaweedfs-csi.yaml` does not include TLS configuration by default. To enable TLS, it is recommended to use [Helm](#kubernetes-helm) with `tlsSecret` configured. If you must use static manifests, you will need to manually patch the `seaweedfs-mount` and `seaweedfs-node` DaemonSets to include the necessary TLS environment variables and volume mounts.

### Uninstall

```
$ kubectl delete -f deploy/kubernetes/sample-busybox-pod.yaml
$ kubectl delete -f deploy/kubernetes/sample-seaweedfs-pvc.yaml
$ kubectl delete -f deploy/kubernetes/seaweedfs-csi.yaml
```

## Kubernetes (helm)

### Install

1. Clone project
```bash
git clone https://github.com/seaweedfs/seaweedfs-csi-driver.git
```
2. Edit `./deploy/helm/seaweedfs-csi-driver/values.yaml` if required and Install
```bash
helm install --set seaweedfsFiler=<filerHost:port> seaweedfs-csi-driver ./deploy/helm/seaweedfs-csi-driver
```
Example with multiple filers :
```bash
helm install seaweedfs-csi-driver ./deploy/helm/seaweedfs-csi-driver/ \
  --namespace seaweedfs-csi-driver \
  --set seaweedfsFiler="<filerHost:port>\,<filerHost:port>\,<filerHost:port>\,<filerHost:port>\,<filerHost:port>"
```

### Uninstall

```bash
helm uninstall seaweedfs-csi-driver
```

# Update (Safe rollout)
Updating seaweed-csi-driver DaemonSet (DS) will break processeses who implement fuse mount:
newly created pods will not remount net device.

For safe update set `node.updateStrategy.type: OnDelete` for manual update. Steps:

  1. delete DS pods on the node where there is no seaweedfs PV
  2. cordon or taint node
  3. evict or delete pods with seaweedfs PV
  4. delete DS pod on node
  5. uncordon or remove taint on node
  6. repeat all steps on [all nodes]

## Restore mount tracking after a node plugin restart

Set `node.mountStateDir: /csi/mount-state` to let the node plugin keep mount
records in its existing host-backed driver directory. The node image must
support `--mountStateDir`; v1.4.40 and older exit on the unknown flag. The node
plugin records staging settings and publish targets as CSI requests succeed. On
startup it checks those records against the node's mount table and restores
tracking before the mount health monitor runs.

This covers mounts recorded with this option enabled that still have a
staging mount. Detached publish targets are skipped. After the mount service
restarts, the health monitor can remount these volumes so existing consumers
can open files again. Files that were already open on the dead FUSE connection
must be reopened by the application.

A record also names the mount service endpoint that mounted the volume. When
the node plugin is restarted with a different `--mountEndpoint`, it still stops
such a mount through the mount service that started it, so the socket of that
service has to stay reachable from the node plugin. Once that service no longer
listens, the node plugin detaches what is left of its mounts on the host, as it
does after a mount service restart. A volume that the health monitor mounts
again moves to the current mount service.

Unstage tries to remove the volume's record. If a mount is detached and the
node plugin cannot update or remove the record, it logs a warning and completes
teardown. Startup skips records with neither a staging mount nor a publish
bind left, and ignores temporary files left by interrupted writes. It leaves
these files on disk.

## Run a new mount service next to the old one

Replacing a mount service pod stops every weed mount on its node. A new mount
service build can reach a node without that, if it runs next to the old one
until the old one has drained. The chart deploys a single mount service
DaemonSet, so for now the second one has to be created outside of it.

  1. Run the new mount service as a second DaemonSet with an `--endpoint` of
     its own: another socket in the directory of the old one, where the node
     plugin reaches both and finds the local sockets of all weed mounts. The
     new service has to be newer than v1.4.40: an older one cannot be asked
     which mounts are its own, and the node plugin then keeps using the
     staging mounts of the old service.
  2. Restart the node plugin with the new endpoint as `--mountEndpoint`, and
     with `--mountStateDir` if it is not set yet. If the node has staging
     mounts from before the mount state recorded mount services, also name
     the old endpoint as `--previousMountEndpoint`. The weed mounts keep
     running; they belong to the mount services.
  3. When the pods that were started before the switch have ended, delete the
     old DaemonSet.

From step 2 on, the new service makes the new mounts. A pod that starts while
other pods still use a staging mount of the old service gets a weed mount of
its own, with its own cache. When a pod of the volume is published or
unpublished and no pod uses that staging mount any more, the node plugin
stops it through the old service and stages the volume again through the
new one, and later pods share that mount as usual. If the node plugin cannot
list the mounts on the node or the old service does not answer, it keeps the
old staging mount and tries again at the next publish or unpublish.

The node plugin replaces a staging mount this way only if it knows the mount
service that made it, because only that service can stop the mount and be
waited for. The mount state names the service of the mounts it has recorded
with a csi image newer than v1.4.40. For an older staging mount that the new
service does not hold, `--previousMountEndpoint` names it: such a mount is
taken to be that service's, so name only the service that the node plugin
mounted through before. Without the option, such a mount stays until the
volume is unstaged or the old DaemonSet is deleted; the health monitor then
stages the volume again through the new service. Until then every new pod of
that volume runs a weed mount of its own, which takes more memory and cache
space on a node where many pods use the volume.

### Moving mounts without waiting for pods

With a weed that has the mount handover in both mount services, the node
plugin does not wait for the pods to end. A `weed mount` that is started with
the same arguments on a directory that is a live mount takes that mount over:
open files, locks and working directories carry on, with a pause of a few
milliseconds (about 1.35 ms per 1000 inodes the kernel holds), and the old weed
exits without unmounting. If the running weed refuses, the new one exits and
the old one keeps serving. The cache of the new weed starts empty.

  - When a pod is published and another service holds the staging mount, the
    node plugin asks the current service to take that mount over first, and
    the pod binds it. If that is refused, a pod gets a mount of its own as
    described above.
  - With `--previousMountEndpoint` set, a loop takes over the mounts that the
    previous service holds, staging mounts and pod mounts, one every 10 seconds.
  - A volume whose takeover failed is left alone for 10 minutes. A mount whose
    weed has no handover (nothing answers on its `.handover.sock` next to the
    local socket) is not asked for a takeover and ends with its pods as before.

Both mount services need a version with the `/takeover` request: the current
one to take mounts over, and the one that holds a mount so that it leaves the
mount alone after its weed handed it over (an older service unmounts the
target of every weed mount that exits). The node plugin asks the service that
holds a mount first, and leaves the mounts of an older one to end with their
pods. The weed of the old service needs the handover. If the current service
does not know the request, the node plugin logs it once and stops trying. A
takeover holds the volume lock for its whole length, which includes the flush
of dirty data in the running weed; a kubelet call for that volume waits
meanwhile.

A node is done when the node plugin logs
`the previous mount service <endpoint> holds no mounts on this node`. The node
plugin asks the previous service itself (`/list`), and logs the line only when
that service answers that it holds no mount, once, when the last one has gone.
It checks on at the same interval, so a pod of an old service that appears
later is moved too. Then the old mount service pod can be deleted on that node.
If the line does not come, some mount is still held: look for the
`taking over the mount ... failed` warnings, for mounts of an older weed, and
for the warning about a mount that the previous service holds and the node
plugin has no record of (for example without `--mountStateDir`): such a mount
is not moved, and the old service has to stay until it ends.

### Moving mounts to another weed in place

A mount service can also move the mounts it holds to another `weed` binary
without a second service. It runs the file that `--weedBinary` names, with
symlinks resolved, and looks at that file every 10 seconds. To change the
weed, put the new weed in a file of its own and point a symlink at it (create
the new link under a temporary name and rename it over the old one). A mount whose weed runs another file than the current one is moved
through the handover described above: the service starts the new weed with the
mount's own arguments, the new weed takes the mount over, and the old weed
exits. The pause is a few milliseconds, and open files, locks and working
directories carry on.

  - At most one mount is moved every 10 seconds, the first by target path; a
    move that takes longer delays the next one.
  - If the running weed refuses, the new one exits and the old one keeps
    serving; that mount is tried again after 10 minutes.
  - A mount whose weed has no handover keeps its weed and is not asked; the
    service logs that once.
  - A mount that another mount service is taking over is left to it: a mount
    is moved only while its own weed answers on the handover socket.
  - Nothing is moved to a weed without the handover, which would mount the
    target anew instead of taking it over. The service asks each new file once,
    by `weed mount -h`, whose help names the handover socket in every weed that
    has it; for a weed without it, running mounts keep their weed and new
    mounts start the new one.
  - The cache of the new weed starts empty.
  - Both weeds run in the mount service pod for a moment, which counts against
    its memory limit.
  - Requests for the volume are answered while its mount moves: no lock is
    held while the new weed takes the mount over.
  - `/list` shows the binary of each mount's weed, and the one a new mount
    would run. Once the old weed has exited, it shows the new weed's binary;
    `replacing` stays set until the new weed is the mount's process.

With the default `--weedBinary=weed`, a file that does not change, nothing is
moved. A new build of the mount service itself still needs a second
DaemonSet, as described above.

# Testing

1. Create a persistent volume claim for 5GiB with name `seaweedfs-csi-pvc` and storage class `seaweedfs-storage`. The requested size is applied as a quota to the SeaweedFS collection used by the mount.
```
$ kubectl apply -f deploy/kubernetes/sample-seaweedfs-pvc.yaml
```
2. Verify if the persistent volume claim exists and wait until its the STATUS is `Bound`
```
$ kubectl get pvc
```
3. After its in `Bound` state, create a sample workload mounting that volume
```
$ kubectl apply -f deploy/kubernetes/sample-busybox-pod.yaml
```
4. Verify the storage mount of the busybox pod
```
$ kubectl exec my-csi-app -- df -h
```

# Capacity limits

For dynamically provisioned volumes, `resources.requests.storage` is enforced by
the SeaweedFS FUSE mount and reported by `df`. Once the mount observes that the
quota has been reached, further writes fail with `ENOSPC`. PVC expansion updates
the mount quota.

The quota is collection-based and enforced by each CSI-managed mount, rather
than stored as an authoritative server-side limit. By default, every dynamic
volume gets its own collection, so its quota is isolated. If multiple volumes
are configured to use the same `collection`, their usage is shared and they do
not have independent per-directory quotas. Writes through another SeaweedFS
client that does not use the quota-configured mount are not restricted by this
CSI quota.

Because enforcement is mount-side, concurrent writers on different mounts can
briefly exceed the configured capacity before collection usage is refreshed.

For statically provisioned Kubernetes volumes, the driver reads
`spec.capacity.storage` from the PersistentVolume matching
`spec.csi.volumeHandle`. Other orchestrators receive `volumeCapacity` from
dynamic `CreateVolume` calls; static integrations can provide the same value in
bytes through the volume context.

# Static and dynamic provisioning

A volume is a folder on the filer, so only `volumeMode: Filesystem` is supported: a claim with `volumeMode: Block` is refused.

By default, driver will create separate folder (`/buckets/<volume-id>`) and will use separate collection (`volume-id`)
for each request. Sometimes we need to use exact collection name or change replication options.
It can be done via creating separate storage class with options:

```
kind: StorageClass
apiVersion: storage.k8s.io/v1
metadata:
  name: seaweedfs-special
provisioner: seaweedfs-csi-driver
parameters:
  collection: mycollection
  replication: "011"
  diskType: "ssd"
```

There is another use case when we need to access one folder from different pods with ro/rw access.
In this case we do not need additional StorageClass. We need to create PersistentVolume:

```
apiVersion: v1
kind: PersistentVolume
metadata:
  name: seaweedfs-static
spec:
  accessModes:
  - ReadWriteMany
  capacity:
    storage: 1Gi
  csi:
    driver: seaweedfs-csi-driver
    volumeHandle: dfs-test
    volumeAttributes:
      collection: default
      replication: "011"
      path: /path/to/files
      diskType: "ssd"
    readOnly: true
  persistentVolumeReclaimPolicy: Retain
  volumeMode: Filesystem
```

and bind PersistentVolumeClaim(s) to it:

```
apiVersion: v1
kind: PersistentVolumeClaim
metadata:
  name: seaweedfs-static
spec:
  storageClassName: ""
  volumeName: seaweedfs-static
  accessModes:
  - ReadWriteMany
  resources:
    requests:
      storage: 1Gi
```

# VolumeAttributesClass

Mount-time parameters can be changed on a **bound** PVC through
[VolumeAttributesClass](https://kubernetes.io/docs/concepts/storage/volume-attributes-classes/),
without recreating the volume:

```
apiVersion: storage.k8s.io/v1
kind: VolumeAttributesClass
metadata:
  name: seaweedfs-ssd
driverName: seaweedfs-csi-driver
parameters:
  diskType: "ssd"
  concurrentReaders: "64"
```

```
apiVersion: v1
kind: PersistentVolumeClaim
metadata:
  name: my-pvc
spec:
  volumeAttributesClassName: seaweedfs-ssd
  ...
```

Modifiable parameters are the mount-time knobs: `diskType`, `replication`,
`ttl`, `dataCenter`, `dataLocality`, `uidMap`, `gidMap`, `chunkSizeLimitMB`,
`volumeServerAccess`, `readRetryTime`, `concurrentReaders`,
`concurrentWriters`, `cacheCapacityMB`, `cacheMetaTtlSec`, `writebackCache`,
`metadataFlushSeconds`, `dlm`. Structural keys (`collection`, `path`,
`parentDir`, `volumeName`, capacity) are rejected, as are invalid values
(unknown `dataLocality`, non-integer numeric options, non-boolean flags).

For regenerable-data workloads (build caches, scratch workspaces) a
writeback-profiled class trades crash-safety for write throughput:

```
apiVersion: storage.k8s.io/v1
kind: VolumeAttributesClass
metadata:
  name: seaweedfs-writeback
driverName: seaweedfs-csi-driver
parameters:
  writebackCache: "true"
  metadataFlushSeconds: "300"
```

`writebackCache=true` enables FUSE writeback caching — data accepted before
the last flush is lost if the mount crashes. `metadataFlushSeconds` is
unrelated to that window: it periodically flushes file **metadata** to the
filer so long-running writes are not purged by `volume.fsck`; it does not
make cached data crash-safe.

`dlm` is mutually exclusive with `writebackCache`: weed mount runs
single-writer under writeback and silently disables the distributed lock
manager when both are requested, so the driver rejects the combination at
modify/create time. Set `dlm` on a separate class (without writeback) when
concurrent mounts need coordination.

Notes:

- A class applied when the PVC is created reaches the first mount directly.
  Changing the class of a bound PVC persists the accepted parameters on the
  filer (under `/.csi/vac/<volume>`, outside `/buckets`); the volume picks
  them up at its next stage (pod restart or reschedule).
- The entry is removed with the volume on `DeleteVolume`.
- On a filer with security enabled the store signs requests with the
  `jwt.filer_signing.key` / `jwt.filer_signing.read.key` from the mounted
  `security.toml`; the chart mounts it into both plugin containers. Set
  `vacStore.useTls` so the tokens are not sent over plain HTTP.
- A filer whose HTTP port requires client certificates (`[https.filer]`
  without `disable_tls_verify_client_cert`) needs `vacStore.useTls` and an
  `[https.client]` `cert` / `key` pair in that `security.toml` (or the
  `WEED_HTTPS_CLIENT_CERT` / `WEED_HTTPS_CLIENT_KEY` env vars); the store
  presents it like every other SeaweedFS HTTP client. With `tlsSecret` set
  the pair can point at `/var/run/secrets/app/tls/tls.crt` and `tls.key`.
- The cluster's `csi-resizer` must support VolumeAttributesClass against the
  k8s API version in use: released v1.14.0 still watches the
  `storage.k8s.io/v1beta1` API removed in Kubernetes 1.34 — use a build from
  master (or a newer release once available).

# DataLocality

DataLocality (inspired by [Longhorn](https://longhorn.io/docs/latest/high-availability/data-locality/)) allows instructing the storage-driver which volume-locations will be used or preferred in Pods to read & write.

It auto-sets mount-options based on the location a pod is scheduled in and the locality-option wanted.
The option can be set and overridden in *Driver*, *StorageClass* and *PersistentVolume*.

## Setup

Change the type of locality

Level               | Location
------------------- | --------
Driver              | Helm: `values.yaml` -> `dataLocality` <br> Or `DaemonSet` -> Container `csi-seaweedfs-plugin` -> args `--dataLocality=`
StorageClass        | `parameter.dataLocality`
PersistentVolume    | `spec.csi.volumeAttributes.dataLocality`

Driver < StorageClass < PersistentVolume

## Available options

Option                  | Effect
----------------------- | ------
`none` (default)                 | Changes nothing
`write_preferLocalDc`   | Sets the `DataCenter`-mount-option to the current Node-DataCenter, making writes local and allowing reads to occur wherever read data is stored. [More Details](#`write_preferLocalDc`)

## Requirements

Volume-Servers and the CSI-Driver-Node need to have the locality-option `DataCenter` correctly set (currently only this option is required).

This can be done manually (although quite tedious) or injected by the Container-Orchestration.

### Automatic injection

**Kubernetes**

Unfortunately Kubernetes doesnt allow grabbing node-labels, which contain well-known region-labels, and setting them as environment-variables.
The DownwardAPI is very limited in that regard. (see [#40610](https://github.com/kubernetes/kubernetes/issues/40610))

Therefore a workaround must be used. [KubeMod](https://github.com/kubemod/kubemod) can be used based on [this comment](https://github.com/kubernetes/kubernetes/issues/40610#issuecomment-1364368282). This of course requires KubeMod to be installed.

You can activate it in the Helm-Chart `values.yaml` -> `node.injectTopologyInfoFromNodeLabel.enabled`.
`node.injectTopologyInfoFromNodeLabel.labels` decides which labels are grabbed from the node.

It is recommended to use [well-known labels](https://kubernetes.io/docs/reference/labels-annotations-taints/#topologykubernetesioregion) to avoid confusion.

# Node topology

When the driver only runs on some nodes, report the labels of those nodes as accessible topology. `CSINode.spec.drivers[].topologyKeys` then gets populated, provisioned PVs get a matching `nodeAffinity` and the scheduler stops placing pods with SeaweedFS PVCs on nodes without the driver.

Level               | Location
------------------- | --------
Driver              | Helm: `values.yaml` -> `topologyKeys` <br> Or args `--topologyKeys=` on Container `csi-seaweedfs-plugin` (`DaemonSet`) and Container `seaweedfs-csi-plugin` (`Deployment`)

```yaml
topologyKeys:
  - topology.kubernetes.io/zone
```

Every key is looked up in the labels of the node the driver runs on; keys the node does not have are skipped. The CSI spec asks for a single key prefix across all topology keys, so prefer keys such as `topology.kubernetes.io/zone` and `topology.kubernetes.io/region` together. A StorageClass can then restrict where volumes are provisioned:

```yaml
allowedTopologies:
  - matchLabelExpressions:
      - key: topology.kubernetes.io/zone
        values:
          - zone-a
```

The node ServiceAccount needs `get` on `nodes`, which the Helm chart already grants.

# License
[Apache v2 license](https://www.apache.org/licenses/LICENSE-2.0)

# Code of conduct
Participation in this project is governed by [Kubernetes/CNCF code of conduct](https://github.com/kubernetes/community/blob/master/code-of-conduct.md)
