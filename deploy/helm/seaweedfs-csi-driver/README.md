# Container Storage Interface (CSI) for SeaweedFS

[Container storage interface](https://kubernetes-csi.github.io/docs/) is an [industry standard](https://github.com/container-storage-interface/spec/blob/master/spec.md) that enables storage vendors to develop a plugin once and have it work across a number of container orchestration systems.

[SeaweedFS](https://github.com/seaweedfs/seaweedfs) is a simple and highly scalable distributed file system, to store and serve billions of files fast!

See [seaweedfs-csi-driver](https://github.com/seaweedfs/seaweedfs-csi-driver) for the source for this CSI plugin.

## Installing

Add the Helm repository:

```bash
helm repo add seaweedfs-csi-driver https://seaweedfs.github.io/seaweedfs-csi-driver/helm
helm repo update
```
  
Install the chart. You will need to specify the location of the SeaweedFS filer URL by either running:

```bash
helm install --set seaweedfsFiler=<filerHost:port> my-seaweedfs-csi-driver seaweedfs-csi-driver/seaweedfs-csi-driver
```

Or by configuring a seaweedfs-overrides.yaml file containing (for example):

```yaml
# For a SeaweedFS instance running locally under the "seaweed" namespace - adjust for your configuration
seaweedfsFiler: "seaweedfs-filer.seaweed.svc.cluster.local:8888"
```

And running:

```bash
helm install my-seaweedfs-csi-driver seaweedfs-csi-driver/seaweedfs-csi-driver -f seaweedfs-overrides.yaml
```

Additional `weed mount` flags can be passed to every volume:

```yaml
mountExtraArgs:
  - -debug
  - -debug.port=6062
  - -readerCacheSizeMB=256
  - -memoryLimitMB=768
```

Arguments managed by the CSI driver, including `-dir`, `-filer`, and
`-localSocket`, cannot be overridden.

## Upgrading weed

The mount service pods are not replaced on an upgrade (`OnDelete`): replacing
one stops the weed mounts on its node. The weed of a new `mountService.image`
reaches the running mounts anyway. A node plugin pod, when it starts, copies
`/usr/bin/weed` of that image into `bin/` of the mount service's host directory
(`mountService.hostPath`, `/var/lib/seaweedfs-mount` by default) and points
`bin/weed` there at it. The mount service starts weed from that link, and when
the link changes it moves its mounts to the new weed through the weed handover,
one every 10 seconds; each mount pauses for a few milliseconds.

```bash
helm upgrade my-seaweedfs-csi-driver seaweedfs-csi-driver/seaweedfs-csi-driver \
  --reuse-values --set mountService.tag=<new tag>
```

  - The node plugin pods are replaced as `node.updateStrategy` says; with
    `OnDelete`, a node moves when you delete its node plugin pod. A node plugin
    pod is ready before the mount service has moved the mounts of its node, so
    more nodes than `maxUnavailable` can be moving at once.
  - `helm rollback` moves the mounts back the same way.
  - A mount whose weed has no handover keeps its weed until it ends. If the new
    weed has no handover, all mounts keep theirs, and only new mounts start it.
  - A mount service pod stages the weed of its own image only when no complete
    weed is staged. It is not replaced on an upgrade, so when it starts again,
    after a node restart for example, its image can be older than the node
    plugin's. A mount service pod that you replace starts with the weed staged
    on its node: with `node.updateStrategy` `OnDelete`, replace the node plugin
    pod of a node before its mount service pod.

This works with mount service pods that run with
`--weedBinary=<mountService.socketDir>/bin/weed` and watch that file. Pods
started from an earlier version of this chart run the weed of their own image,
new mounts included, and a mount service that does not watch the file starts
new mounts with the staged weed but leaves running ones alone. Replace such pods
once, without stopping their mounts, as described in
[Run a new mount service next to the old one](https://github.com/seaweedfs/seaweedfs-csi-driver#run-a-new-mount-service-next-to-the-old-one);
after that, upgrades of weed need no new mount service pods. A new build of the
mount service itself still needs its pods replaced that way.

## Usage

See [Testing](https://github.com/seaweedfs/seaweedfs-csi-driver#testing) on some usage examples.
