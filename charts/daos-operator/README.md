<!-- SPDX-License-Identifier: Apache-2.0 -->
<!-- Copyright 2026 Gluesys Co., Ltd. -->

# daos-operator

Run [DAOS](https://docs.daos.io/) on Kubernetes: an operator for the DAOS system,
pools and containers, a CSI driver that mounts a container as a `ReadWriteMany`
volume, an S3 gateway, and a reference vLLM + LMCache workload that uses a DAOS
container as its KV cache.

## What it installs

| Resource | Purpose |
|---|---|
| `DaosSystem` | the engines: node selection, fabric, storage tiers, management-service replicas |
| `DaosPool` | a pool (`dmg pool create`), redundancy factor, rank set, space warnings |
| `DaosContainer` | a container in a pool (POSIX or unstructured) |
| `S3Service` | a versitygw gateway serving one pool over S3 |
| CSI driver | `dfuse` mounts as RWX PVs, one container per volume |

Destructive steps never happen on their own. `dmg storage format` and every
destroy wait for a human to put an approval annotation on the resource; the
operator drops the annotation after one attempt, whatever the outcome.

## Requirements

- Kubernetes 1.29+ (native sidecars)
- DAOS 2.8 server/client images the operator can pull
- **hostNetwork for every DAOS client.** `daos_agent` hands the client an
  interface name and the servers must reach the client at the address it
  advertises; a pod-network client sits behind the CNI's masquerade and every RPC
  ends in `DER_TIMEDOUT`. A cluster that enforces Pod Security therefore
  needs a `privileged` exception for these pods.
- **On an RDMA fabric** (`ofi+verbs`, `ucx`) clients also need the verbs devices:
  without `/dev/infiniband` the libfabric verbs provider fails to initialise.
  Set `rdma: true` on the workloads that need it.
- Hugepages on every server node. `kdev` and `file` storage classes do not avoid
  this: DAOS drives all three classes through SPDK.
- Clocks in sync across server nodes. DAOS uses a hybrid logical clock; a node
  whose clock drifts is accepted into the system and then blocks aggregation,
  which surfaces much later as `DER_NOSPACE` on a pool that looks empty.

## Install

```bash
helm install daos-operator oci://ghcr.io/gluesys/charts/daos-operator --version 0.4.6 \
  --namespace daos-system --create-namespace
```

### Verify the chart signature

Chart releases from 0.1.3 on are signed with cosign. The public key is `cosign.pub` at the
root of the project repository:

```text
-----BEGIN PUBLIC KEY-----
MFkwEwYHKoZIzj0CAQYIKoZIzj0DAQcDQgAEZahht5lUkAFpk1OvQtGEsU/ebjwr
2EZOQop3sDPmmVdmLI/VN9A7RcktCWkxav0oZYbUl89MMGzuEy2ohCV/FA==
-----END PUBLIC KEY-----
```

```bash
cosign verify --key cosign.pub ghcr.io/gluesys/charts/daos-operator:0.4.6
```

`values.schema.json` types the values the chart ships; Helm rejects a value of the wrong
type at install time. Keys the schema does not list are accepted.

The chart's default image references point at the registry this project is built
in. Override them for your own registry:

```yaml
image:
  repository: <your-registry>/daos-operator
system:
  spec:
    images:
      server: <your-registry>/daos-server:2.8.0
      agent:  <your-registry>/daos-agent:2.8.0
      admin:  <your-registry>/daos-admin:2.8.0
      client: <your-registry>/daos-client:2.8.0
```

## Upgrade

Helm installs `crds/` once and never upgrades them, so apply the new CRDs first,
then upgrade the release:

```bash
helm pull oci://<registry>/charts/daos-operator --version <new> --untar -d /tmp/daos-operator-<new>
kubectl apply --server-side --force-conflicts -f /tmp/daos-operator-<new>/daos-operator/crds/
helm upgrade daos-operator oci://<registry>/charts/daos-operator \
  --version <new> --namespace daos-system --reset-then-reuse-values
```

Use `--reset-then-reuse-values` (Helm 3.14 or later), or pass your full values file with
`-f`. `--reuse-values` takes the previous release's values in place of the new chart's
defaults, so the maps the new chart added are missing. The templates allow for that from
chart 0.3.0 on, but from 0.2.1 the upgrade fails to render (`nil pointer evaluating
interface {}.enabled` at `.Values.metrics.enabled`). `--reset-then-reuse-values` starts
from the new chart's defaults and keeps only the values you set. Either way a value you
set is kept, image tags included: if you pinned `image.tag`, `hostprep.defaultImage` or
`csi.image.tag`, set them to the new release too, or the old images stay.

Skipping the CRD step loses the new fields, and how depends on how the change is
applied. A client-side merge patch (Helm 3, Helm 4 upgrading a release Helm 3
installed, `--server-side=false`, `kubectl patch`) gets only a warning (`unknown field
"spec.client.fabricSubnet"`): the field is dropped, the rest of the change is applied
and the upgrade succeeds, so a new setting is lost without an error. Server-side apply
(Helm 4 on a release it installed, `--server-side=true`, `kubectl apply --server-side`)
and `kubectl apply` or `replace` refuse the whole change instead (`field not declared
in schema`, `strict decoding error`). Helm 4's default, `--server-side=auto`, keeps the
method the release was last applied with.

Upgrading the release replaces the operator; it does not restart the engines. A new
`spec.images.server` only reports `Upgrading=Pending`. The full-stop engine upgrade
starts when you approve it with `kubectl daos system upgrade <system> [--image I] --yes`, after
draining clients. The approval is consumed whatever happens, including when there
is nothing to upgrade.

The CSI node plugin's image follows the chart, so a new chart version restarts it.
With `csi.mountMode: process` (the default) that cuts the DAOS volumes of the pods
running on each node until those pods are recreated, and the default update strategy
does it one node at a time as soon as the DaemonSet changes. To choose when, upgrade
with `--set csi.nodeUpdateStrategy.type=OnDelete`, then on each node drain the pods
that use DAOS PVCs, delete that node's `daos-csi-node` pod and let the pods come
back. With `csi.mountMode: pod` a plugin restart leaves running volumes alone;
switching from `process` to `pod` is itself such a restart, so drain first.

**Host mounts restart on any chart version change with `RollingUpdate`.** The
`hostMounts` DaemonSets carry the chart's version labels in their pod template, so a
new chart version, even one that changes nothing else, changes every one of them. With
the default `updateStrategy: OnDelete` nothing restarts until you delete a pod; with
`RollingUpdate` dfuse restarts on each node right away, and consumers that bound a
directory inside the mount get `ENOTCONN` until they are restarted
([host-mount.md §3](https://github.com/gluesys/daos-operator/blob/main/doc/host-mount.md#3-users-of-the-mount-and-what-a-dfuse-restart-does-to-them)).
To choose when, set `updateStrategy: {type: OnDelete}` on those entries in the values
file that holds your whole `hostMounts` list and upgrade with `-f` that file (Helm does
not merge a list by index: `--set hostMounts[0]...` alone replaces the list and the
upgrade fails with `hostMounts[].name is required`). Then node by node drain the
consumers, delete that node's host mount pod and let them back.

In pod mode the mount pods wait in a preStop hook while pods on the node still use
their mount (up to `csi.mountPod.drainWait`, default 5m), so `kubectl drain` no
longer takes a volume from under an application that is still shutting down. If a
volume's dfuse dies, the node plugin leaves a `MountLost` Event on its mount pod.
With the StorageClass parameter `remountOnRecover: "true"` it binds the mount into
the pods again once dfuse is back; a container sees that only with
`mountPropagation: HostToContainer` on its volumeMount, and files it held open stay
lost. `csi.mountPropagationWebhook.enabled` (off by default) has the operator add
`HostToContainer` to the volumeMounts of those volumes when a pod is created; a mount
that already sets `mountPropagation` keeps it, and a pod annotated
`daos.gluesys.com/mount-propagation: "off"` is left alone. It does not rebind when the rebound mount would reach both read-only and
writable pods; it leaves a `RemountRefused` Event instead. These need daos-csi
v0.3.2 or later.

Mount pods carry `cluster-autoscaler.kubernetes.io/safe-to-evict: "true"`
(`csi.mountPod.safeToEvict`, default true, daos-csi v0.3.3 or later). Owned by the
Node and using hostPath, they would otherwise keep the cluster autoscaler from ever
scaling down a node with a DAOS volume; the mount follows the pods that use it, and
the preStop wait keeps it until they are gone. The autoscaler caps each pod's grace
at `--max-graceful-termination-sec` (600s by default), so keep `drainWait` under 9m30s.

Each volume on a node is one more mount pod there. The pod is pinned to the node, so
the scheduler does not check that it fits: past the node's `maxPods` (110 by default)
or its allocatable memory (`csi.mountPod.memory`, 256Mi by default) kubelet does not
admit it. Being `system-node-critical`, it first makes kubelet evict lower-priority
pods on the node to free the room (an application with memory requests can be the
one evicted); with nothing to evict the volume does not stage, and the stage error
names the reason. Set
`csi.maxVolumesPerNode` so that the scheduler places no more DAOS volumes on a node
than it can hold: at most `maxPods` minus the other pods the node runs, the allocatable
memory left divided by the mount pod memory, and the allocatable CPU left divided by
100m (each mount pod requests that too). A result of 0 or less means no room; do not
pass 0, which means no limit (daos-csi v0.3.4 or later).

The node plugin, the mount pods and the operator's node pods run as
`system-node-critical`. Some clusters (GKE among them) allow that class only in
namespaces with a ResourceQuota that names it, and refuse those pods elsewhere with
"insufficient quota to match these scopes". The chart creates such a quota in the
release namespace (`criticalPodQuota.enabled`, default true), with no practical
limit; where nothing restricts the class it has no effect. A DaosSystem in another
namespace needs the same quota there.

**Rolling back below v0.3.1 with external pools.** An operator older than v0.3.1
does not know `spec.external` and treats every `DaosPool` as its own: it takes
`metadata.name` as the DAOS label, creates a pool when none has that label, sets
properties back to the spec, and destroys the pool, containers included, when the
`DaosPool` is deleted with `destroy-approved`. So before rolling back, while v0.3.1
still runs, move the workloads off the PVCs of external pools and delete those
`DaosPool`s: v0.3.1 only drops the reference (`DestroyRefused`) and leaves the pool.

## Values

See `values.yaml`. The parts most installations touch:

| Key | Meaning |
|---|---|
| `system.spec.nodeSelector` | which nodes run DAOS servers |
| `system.spec.engines[]` | targets, SCM size, fabric port, storage tiers |
| `system.spec.engines[].bdevTiers[]` | split roles across devices, e.g. NVMe `[wal, meta]` + HDDs `[data]` with both tiers `class: kdev`. The tiers of one engine are all `nvme` or all emulated (`kdev`, `file`): DAOS 2.8 refuses an SPDK `nvme` tier next to a `kdev` one. Note that upstream DAOS treats `kdev` and `file` as emulated NVMe, for development and testing only ("not a supported configuration in a production environment", DAOS 2.8 support matrix); production engines use SPDK `nvme` |
| `system.spec.msReplicas` | management-service replicas (3 for a redundant MS) |
| `csi.enabled` | the CSI driver and its StorageClasses |
| `s3.services[]` | S3 gateways, one per pool |
| `hostMounts[]` | dfuse mounts at a path on the nodes themselves, for software that takes a host directory instead of a PVC (Backend.AI, Slurm, plain Docker); one DaemonSet per entry, `updateStrategy: OnDelete` by default because restarting dfuse cuts the containers that bound the mount (doc/host-mount.md) |
| `vllm.services[]` | reference serving workload for PoCs and tests, not production serving (doc/serving-integration.md has the contract for your own stack); `lmcacheMode: mp` for hybrid-attention models; `rdma: true` on an RDMA fabric; `accelerator: nvidia\|rbln\|custom` picks the device resource and KV connector |

Per-node facts that differ between hosts (NIC name, device paths) come from node
annotations, not from the chart: `daos.gluesys.com/fabric-iface`,
`daos.gluesys.com/bdev-list`, `daos.gluesys.com/bdev-list-<tier>`.

## Documentation

Project documentation lives at
<https://github.com/gluesys/daos-operator>. The engineering notes (ADRs, testbed
records, the GPU deployment guide) are written in Korean; the README there is in
English.
