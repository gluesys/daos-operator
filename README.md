<!-- SPDX-License-Identifier: Apache-2.0 -->
<!-- Copyright 2026 Gluesys Co., Ltd. -->

# daos-operator

Run [DAOS](https://docs.daos.io/) on Kubernetes. The operator manages the DAOS
system, its pools and containers; a CSI driver mounts a container as a
`ReadWriteMany` volume; an S3 gateway serves a pool over S3; and a reference
vLLM + LMCache workload uses a DAOS container as its KV cache.

> **Version 0.3.9** is validated on our own hardware, not yet in
> production, and the API is `v1alpha1`: fields may still change between minor
> releases. See [what was measured](#what-has-been-measured).

## Install

```bash
helm install daos-operator oci://ghcr.io/gluesys/charts/daos-operator \
  --version 0.4.9 --namespace daos-system --create-namespace
```

Images are public at `ghcr.io/gluesys/daos-{operator,csi,server,agent,admin,client}`.
The chart installs the operator alone by default; the CSI driver, S3 gateways and
the vLLM workload are opt-in (`csi.enabled`, `s3.services[]`, `vllm.services[]`).
The vLLM workload is a reference for PoCs and tests; to use the DAOS KV cache from your
own serving stack, see [doc/serving-integration.md](doc/serving-integration.md). What has
been verified, and where, is in [doc/compatibility.md](doc/compatibility.md).

## Upgrade

Helm installs `crds/` once and never upgrades them, so apply the new CRDs first,
then upgrade the release:

```bash
helm pull oci://ghcr.io/gluesys/charts/daos-operator --version <new> --untar -d /tmp/daos-operator-<new>
kubectl apply --server-side --force-conflicts -f /tmp/daos-operator-<new>/daos-operator/crds/
helm upgrade daos-operator oci://ghcr.io/gluesys/charts/daos-operator \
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

**Turn on new fields in a second upgrade.** One `helm upgrade` changes the operator
Deployment and the chart's DaosSystem together, and the old operator keeps running
until the new one takes over: it sees the changed DaosSystem first and reconciles it
with what it knows, ignoring the fields it does not know. Workloads then roll twice,
once from the old operator and once from the new (the client agent DaemonSet did on the
v0.3.7 to v0.3.8 upgrade with `clientAgent.hostSSSD`). Upgrade with your current values
first, wait for `kubectl -n daos-system rollout status deploy/daos-operator`, and only
then set the new release's fields with another `helm upgrade`.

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
([host-mount.md §3](doc/host-mount.md#3-users-of-the-mount-and-what-a-dfuse-restart-does-to-them)).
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

## Uninstall

**Delete the custom resources before the release, while the operator is still
running to act on them.** The chart marks `DaosSystem` with
`helm.sh/resource-policy: keep`, so `helm uninstall` on its own leaves the system
and its server pods behind and takes away the operator that could clean them up.
Everything the system owns — the server StatefulSet, the agent and `hostprep`
DaemonSets, its ConfigMaps, Secrets and Services — is garbage-collected with it,
so deleting the `DaosSystem` first is what actually stops the pods.

```bash
# 1. stop whatever is using the storage (workloads, PVCs)
# 2. containers and pools, if you want the DAOS data gone
kubectl annotate daoscontainer <name> daos.gluesys.com/destroy-approved=true
kubectl delete daoscontainer <name> --wait
kubectl annotate daospool <name> daos.gluesys.com/destroy-approved=true
kubectl delete daospool <name> --wait
# 3. the system, while the operator is still there
kubectl delete daossystem <name> --wait
# 4. the release
helm uninstall daos-operator -n daos-system
# 5. optional: Helm never removes crds/
kubectl delete crd daossystems.daos.gluesys.com daospools.daos.gluesys.com \
  daoscontainers.daos.gluesys.com s3services.daos.gluesys.com
```

What this does and does not remove:

- **Deleting a `DaosSystem` does not touch the data.** The operator does no wipe
  and no reformat on deletion; the DAOS data on the devices stays as it was.
- **Deleting a `DaosPool` or `DaosContainer` does not destroy it either**, unless
  you set `daos.gluesys.com/destroy-approved=true` first. Without the annotation
  the DAOS object is kept, the Kubernetes object just forgets it, and the operator
  emits `PoolOrphaned` / `ContainerOrphaned` telling you what to destroy by hand
  if that is what you meant. Step 2 above is the destructive path — skip it to
  keep the data for a later system.
- **`hostprep` does not revert what it changed on the nodes.** It raises
  `vm.nr_hugepages`, and with `hostPrep.bindNvme: true` it hands unused NVMe to
  SPDK. Neither is undone by uninstalling. The default is `bindNvme: false`, so a
  default install leaves only the raised hugepages. The node annotation
  `daos.gluesys.com/hostprep-status` records what the last run did, and its
  `warnings` list what stops DAOS on that node that hostprep did not fix (a
  filesystem signature to wipe, THP, a kubelet that has not seen the hugepages).
  `hostPrep.disableTHP: true` also sets transparent_hugepage to never, which
  uninstalling does not undo either.

If you already ran `helm uninstall` and are left with a `DaosSystem` and no
operator, bring the operator back alone and then delete it:

```bash
helm install daos-operator oci://ghcr.io/gluesys/charts/daos-operator \
  --version 0.4.9 -n daos-system --set system.create=false
kubectl delete daossystem <name> --wait
helm uninstall daos-operator -n daos-system
```

## Custom resources

| Kind | What it is |
|---|---|
| `DaosSystem` | the engines: node selection, fabric, storage tiers, management-service replicas |
| `DaosPool` | a pool, its redundancy factor, rank set and space warnings |
| `DaosContainer` | a container in a pool, POSIX or unstructured |
| `DaosContainerSnapshot` | one read-only snapshot (DAOS epoch) of a `DaosContainer` |
| `DaosSnapshotPolicy` | periodic snapshots of a `DaosContainer`, the oldest destroyed |
| `S3Service` | a versitygw gateway serving one pool |

Two rules the operator does not break:

- **Nothing destructive happens on its own.** `dmg storage format` and every
  destroy wait for a human to put an approval annotation on the resource. The
  operator consumes the annotation after one attempt, whatever the outcome.
- **There is no second source of truth.** Desired state is the CR spec, actual
  state is the DAOS management service. The operator only compares the two and
  reports what it sees.

### Snapshots are read-only views, not restore points

A `DaosContainerSnapshot` takes one `daos cont create-snap` of a container in its
namespace and records the epoch (`status.epoch`) and when it was taken:

```yaml
apiVersion: daos.gluesys.com/v1alpha1
kind: DaosContainerSnapshot
metadata: {name: ckpt-20261107, namespace: ml}
spec: {containerRef: train-data}
```

DAOS 2.8 cannot roll a container back (`daos_cont_rollback` is not implemented).
To get data back, mount the snapshot read-only and copy what you need out of it.
`spec.volume.claimName` does the mounting part: the operator creates a
`ReadOnlyMany` PVC of that name next to the snapshot, bound to a PV that daos-csi
mounts with `dfuse --snap-epoch` (daos-csi with `snapshotEpoch` support). Writes
fail with `EROFS`. The PV is `Retain`, so deleting the claim never touches the
container; removing `spec.volume`, or the snapshot, removes both.

```yaml
spec:
  containerRef: train-data
  volume: {claimName: ckpt-20261107}   # mount it in a pod like any PVC, readOnly
```

A snapshot keeps the space of everything overwritten or deleted after it, so old snapshots hold pool capacity until they are destroyed.

As with pools and containers, deleting the object keeps the DAOS snapshot unless
`daos.gluesys.com/destroy-approved: "true"` is set first (Event `SnapshotOrphaned`
gives the command to remove it by hand). DAOS 2.8 snapshots have no names (a named
create-snap fails with `DER_NOSYS`), so a snapshot is known by its epoch only. The
operator never takes a second snapshot for one object: if the answer of a
create-snap is lost, the snapshot taken after it that no other object holds is
adopted -- but only when exactly one fits and no other object of the container is
still taking its own; otherwise the object waits (`AdoptAmbiguous`, listing the
candidate epochs) for `daos.gluesys.com/adopt-epoch: "<epoch>"`. Because the time
is the only link, take snapshots of a container this operator manages only through
`DaosContainerSnapshot`: one taken by hand (`daos cont create-snap`) while an
object's create-snap answer is lost can be adopted as that object's, and an
adopted epoch is not re-matched (`adopt-epoch` only applies before adoption). If
that happens, delete the object without `destroy-approved` (both snapshots stay in
DAOS) and remove the unwanted one by hand. One destroyed by
hand is reported (`SnapshotMissing`), not re-taken. Deleting an object while its
create-snap runs waits for the epoch, so an approved delete destroys it too.
`spec.volume.claimName` cannot be changed in place: remove `spec.volume`, then set it again.

Users who only see their own namespace use the CSI path instead (`csi.snapshots.enabled`,
plus the VolumeSnapshot CRDs and snapshot-controller from kubernetes-csi/external-snapshotter):
a `VolumeSnapshot` of a DAOS PVC becomes a `DaosContainerSnapshot`. A PVC with
`dataSource: VolumeSnapshot` and only read-only access modes is the snapshot itself
(`ReadOnlyMany`, no copy, at once); with a writable access mode daos-csi creates a
`DaosContainer` with `restoreFrom` and the claim binds once the copy finished:

```yaml
apiVersion: snapshot.storage.k8s.io/v1
kind: VolumeSnapshot
metadata: {name: ckpt, namespace: ml}
spec: {volumeSnapshotClassName: daos-snapshot, source: {persistentVolumeClaimName: train-data}}
---
apiVersion: v1
kind: PersistentVolumeClaim
metadata: {name: ckpt-ro, namespace: ml}
spec:
  accessModes: [ReadOnlyMany]
  storageClassName: daos-train
  dataSource: {apiGroup: snapshot.storage.k8s.io, kind: VolumeSnapshot, name: ckpt}
  resources: {requests: {storage: 1Gi}}
---
apiVersion: v1
kind: PersistentVolumeClaim
metadata: {name: ckpt-copy, namespace: ml}
spec:
  accessModes: [ReadWriteMany]          # a full, writable copy
  storageClassName: daos-train
  dataSource: {apiGroup: snapshot.storage.k8s.io, kind: VolumeSnapshot, name: ckpt}
  resources: {requests: {storage: 1Gi}}
```

For a writable copy, create a new `DaosContainer` with `spec.restoreFrom`:

```yaml
apiVersion: daos.gluesys.com/v1alpha1
kind: DaosContainer
metadata: {name: train-data-restored, namespace: ml}
spec: {poolRef: train, restoreFrom: {snapshotRef: ckpt-20261107}}
```

After `daos cont create` a Job mounts the snapshot read-only (`dfuse --snap-epoch`,
by pool and container UUID) and the new container, and copies with `cp -a`. (Not
`daos fs copy`: it resolves a dfuse path back to its container and reads the live
data, skipping the snapshot.) It
is a full copy: it takes as long and as much space as the data. The container is
not `Ready` until the copy finished (`RestoreWaiting` until the snapshot was taken,
`RestoreInProgress`, then `status.restoredFrom: <snapshot>@<epoch>`); a failed copy
is reported (`RestoreFailed`) and retried 5 minutes after it failed, which is safe
because the copy overwrites what it wrote; success needs the new container flushed
and unmounted cleanly. One attempt is bounded by
`restoreFrom.deadlineSeconds` (default 24 h). Each attempt pins the snapshot it
reads (`status.restoreSource`: UID, epoch, pool and container UUID), so a snapshot
re-created under the same name meanwhile is not mistaken for it. POSIX containers
only, and within one DAOS system (a snapshot in a pool of another `DaosSystem` is
`RestoreUnsupported`); `restoreFrom` cannot be added to or removed from an existing container. An
approved destroy of the snapshot waits until every copy from it finished.

#### Periodic snapshots and retention

A `DaosSnapshotPolicy` takes a snapshot of one container every `interval` and
keeps the `keep` newest; with `maxAge` it also drops those older than that (the
newest one is always kept):

```yaml
apiVersion: daos.gluesys.com/v1alpha1
kind: DaosSnapshotPolicy
metadata: {name: train-6h, namespace: ml}
spec: {containerRef: train-data, interval: 6h, keep: 8, maxAge: 168h}
```

Each run creates a `DaosContainerSnapshot` named `<policy>-<UTC yyyymmdd-hhmm>`
with the label `daos.gluesys.com/snapshot-policy: <policy>`. **Creating a policy
approves destroying the snapshots it prunes**: it sets
`daos.gluesys.com/destroy-approved: "true"` on them and deletes them (Event
`SnapshotPruned`). Only snapshots carrying its label are counted and pruned, so
snapshots taken by hand or through a `VolumeSnapshot` are never touched. To keep
one of its snapshots for good, remove the label
(`kubectl label daossnap <name> daos.gluesys.com/snapshot-policy-`); one exposed
with `spec.volume` is skipped as well.

One snapshot is taken at a time: while the last one is not taken yet (container
not ready, create-snap failing), the policy waits and reports `SnapshotPending`
instead of piling up more. Runs missed while the operator was down are not made
up; `suspend: true` stops new snapshots but keeps pruning. Deleting the policy
leaves its snapshots as ordinary `DaosContainerSnapshot`s.

### Capacity is per pool, not per PVC

Upstream DAOS 2.8 has no per-container quota (the extended edition does, see the
next section). On upstream, the size a PVC requests is recorded but
not enforced, and `df` inside the volume shows the whole pool: every PVC in a
pool shares that pool's size, and one full PVC fills them all.

To give teams or uses their own capacity, give each its own pool and
StorageClass. The chart does both from one list:

```yaml
csi:
  enabled: true
pools:
  - name: train
    size: 1Ti
    spec: {redundancyFactor: 1, spaceWarningPercent: 85}
    storageClass: {}                       # creates daos-train
  - name: kv
    size: 500Gi
    storageClass: {name: daos-kv, reclaimPolicy: Retain}
```

When a pool passes `spaceWarningPercent` the operator sets `SpaceLow` on the
`DaosPool` and records a `PoolSpaceLow` Event on every bound PVC in that pool, so users who
only see their own namespace (`kubectl describe pvc`) are told too. A PVC bound
while the pool is already low is warned on the next poll; `status.spaceLowClaims`
lists the PVCs told, and each gets `PoolSpaceRecovered` when the pool drops back.
A `storageClass` is only rendered for a pool in the DaosSystem daos-csi serves
(`csi.system`); the chart refuses one for a pool in another system. Pools created this way are
kept on `helm uninstall`, like any `DaosPool`.

### Container quota needs the extended edition of DAOS

Upstream DAOS 2.8 limits space per pool only. The exastor extended edition (see
ADR-005) adds a per-container hard limit, and `DaosContainer.spec.spaceLimit` sets it:

```yaml
spec: {poolRef: train, spaceLimit: 500Gi}
```

The operator does not assume an edition. It creates the container without the
limit and reads `daos cont query`: the extended edition reports space usage
(`status.edition: extended`, `status.spaceUsedBytes`), and only then is the limit
set with `daos cont set-prop space_limit:<bytes>` (plus `space_amp` for an EC file
object class). A new container becomes `Ready` once its limit is set; changing or
removing `spaceLimit` later is applied online without taking it out of service
(condition `SpaceLimit`: `Applied`, or `ApplyFailed`, retried when the spec changes).
On upstream DAOS the field is reported, not enforced (`SpaceLimit=Unsupported`,
`status.edition: upstream`) and the container is served as usual.

daos-csi passes each PVC's size as `spaceLimit` (StorageClass `spaceLimit: "false"`
to opt out), and with `csi.expansion.enabled` growing a PVC moves the limit.

**What an application sees at the limit depends on the DAOS client.** The extended
edition refuses the write with an error code of its own, `DER_DQUOT` (-3001), which its
client turns into `EDQUOT` ("Disk quota exceeded"). An upstream client does not know the
code and returns `EIO` ("Input/output error") instead. The published daos-csi image carries
the upstream client (2.8.0 in v0.3.9), so with extended edition servers a volume that
reached its limit looks like a failing disk. To tell the two apart:

- the client log (the daos-csi node plugin, or the mount pod with `csi.mountMode: pod`)
  has `DER_UNKNOWN(-3001)`;
- the engine log has `quota exceeded: used … > limit …`.

Data already in the volume is not affected. Free space in the volume or grow the PVC. This
does not apply to upstream servers, which have no such limit.

`spaceLimit` must be positive (remove it for no limit). If a limit is changed while
the previous `set-prop` still runs, the value that Job set is recorded and the new
one is set right after.

> **Upgrading:** `spec.spaceLimit` and its status fields are new in the
> `DaosContainer` CRD. Helm never upgrades `crds/`, and an API server with the old
> CRD silently drops the field (so neither a `spaceLimit` nor a CSI PVC size would
> be enforced). Apply the CRDs first (see [Upgrade](#upgrade)).

### A pool with no redundancy stops serving when a rank leaves

`redundancyFactor: 0` is a valid choice — it is what a pool on a single fault
domain needs — but it has a consequence that is easy to meet by accident and
hard to read when you do.

**When a rank leaves (a node reboot, a drain, an engine failure), every
container in that pool becomes UNCLEAN and refuses to open**: `DER_RF`, *failures
exceed RF*. A dfuse mount of it returns `EIO` for everything. **This is sticky by
design: DAOS does not clear it, even after the rank is reintegrated and the pool
is whole again.** (The DAOS user docs say otherwise for rd_fac 0; the DAOS
maintainers confirmed the docs are wrong.)

**Getting the rank back can destroy the data.** Under DAOS 2.8's default
reintegration mode, `data_sync`, reintegration first discards everything on the
returning rank and then rebuilds it from other copies — and a pool with no
redundancy has none. The operator therefore **refuses to reintegrate a rank that
holds a `redundancyFactor: 0` pool with `data_sync` reintegration** (or a pool
whose mode it does not know). If the data on that rank is expendable, say so
explicitly:

```bash
kubectl daos rank reintegrate <sys> --ranks=<N> --discard-data
```

The operator creates `redundancyFactor: 0` pools with `reintegration:incremental`,
which does not discard the returning rank's data. Be aware that the DAOS
maintainers describe incremental reintegration as **not functional in DAOS
2.8**; in our reboot tests the data was intact afterwards, but that is not a
guarantee from DAOS.

A pool whose data is expendable (a cache, scratch) can choose the supported path
instead and declare the loss once, at creation:

```yaml
spec:
  redundancyFactor: 0
  properties: {reintegration: data_sync}   # a returning rank comes back empty
```

Such a pool is reintegrated without `--discard-data`. `no_data_sync` is refused
for these pools: it rejects every write.

**The choice is fixed.** Once the pool exists, `spec.redundancyFactor` and
`spec.properties.reintegration` cannot be edited (create a new DaosPool
instead), and the operator keeps the pool on that mode: if it is changed in
DAOS (`dmg pool set-prop`), the operator sets it back and emits
`ReintegrationModeDrift` (not for a [`spec.external`](#a-pool-someone-else-manages) pool). A redundant pool without the property is left on
whatever DAOS has. `kubectl get daospool -o wide` shows the mode DAOS reports.

After the rank is back, the containers stop with `Ready=False` and reason
`FailuresExceedRF`, and the status message carries the command. **Check the data
first**, then clear it by hand:

```bash
daos cont set-prop <pool> <cont> --properties status:healthy
```

If you accept that risk for a pool, annotate the DaosPool with
`daos.gluesys.com/auto-clear-unclean: "true"`. The operator then clears its
containers itself, but only when the pool uses incremental reintegration, every
target is back and rebuild has finished. Watch for the `ContainerUnclean` and
`ContainerHealthRestored` events.

> **Upgrading:** automatic clearing used to be on for every incremental pool; it
> is now off unless the pool carries the annotation above. It also relies on a
> `status` field that Helm will not add to an existing install, because Helm
> never upgrades `crds/`. Apply the CRDs first (see [Upgrade](#upgrade)).

### When ranks drop out and come back

The operator starts engines that died under a Ready server pod (`dmg system
start`), and it also brings back an engine that is still running but that the
management service marked `excluded`. That happens when the network splits: the
ranks the management service could not reach are excluded, and when the link
returns their engines are alive but outside the system. A plain start does
nothing for them, so when a start DAOS accepted leaves a rank excluded, the next
attempt runs `dmg system stop --force` on that rank and then starts it, and it
rejoins. Pool membership is not touched: a pool that excluded the rank's targets
still waits for `kubectl daos rank reintegrate`.

An attempt the management service never received does not count. After three
attempts the operator says so (`EngineRestartGaveUp`) and keeps trying every 30
minutes, because an outage can outlast the first attempts.

A pool whose pool-service replicas sit mostly on the ranks that dropped out loses
its quorum: its query and all I/O on it hang until those ranks are back. Kubernetes
keeps events for only an hour, so the operator repeats the warning while it lasts.
`PoolUnanswered` (DaosPool) and `RanksDown` (DaosSystem) come after 10 minutes and
then every 30 minutes. For alert rules, the operator's metrics endpoint
(`metricsBindAddress`) exports these gauges:

| Metric | Meaning |
|---|---|
| `daos_operator_pool_unanswered_seconds{pool}` | how long DAOS has not answered the pool's query (0 when it answers) |
| `daos_operator_system_ranks_down{system}` | ranks not joined, not counting ranks stopped or admin-excluded on purpose |
| `daos_operator_system_ranks_down_seconds{system}` | how long the system has been not Ready with ranks down |

```yaml
- alert: DaosPoolUnanswered
  expr: daos_operator_pool_unanswered_seconds > 600
- alert: DaosRanksDown
  expr: daos_operator_system_ranks_down_seconds > 600
```

With `metrics.enabled=true` the chart puts the endpoint behind the Service
`<release>-metrics` (labels `app.kubernetes.io/name: daos-operator`,
`app.kubernetes.io/component: metrics`). With the default `metrics.secure=true` it
serves HTTPS and authorizes each scrape: the scraper sends its service account token,
and that account needs `get` on the non-resource URL `/metrics` (the Prometheus role of
kube-prometheus-stack has it).

A token must only go to a server the scraper has verified. Give the endpoint a
certificate for the Service name, in a `kubernetes.io/tls` Secret in the release
namespace, and name it in `metrics.certSecret`; without one the operator serves a
self-signed certificate made at each start, which nothing can verify. With
cert-manager:

```yaml
apiVersion: cert-manager.io/v1
kind: Certificate
metadata: {name: daos-operator-metrics, namespace: daos-system}
spec:
  secretName: daos-operator-metrics-cert
  dnsNames: [daos-operator-metrics.daos-system.svc]
  issuerRef: {name: <your issuer>, kind: ClusterIssuer}
```

```sh
helm upgrade daos-operator ... --set metrics.enabled=true \
  --set metrics.certSecret=daos-operator-metrics-cert
```

```yaml
apiVersion: monitoring.coreos.com/v1
kind: ServiceMonitor
metadata:
  name: daos-operator
  namespace: daos-system
  labels: {release: kube-prometheus-stack}   # what your Prometheus selects
spec:
  selector:
    matchLabels: {app.kubernetes.io/name: daos-operator, app.kubernetes.io/component: metrics}
  endpoints:
    - port: metrics
      scheme: https
      bearerTokenFile: /var/run/secrets/kubernetes.io/serviceaccount/token
      tlsConfig:
        serverName: daos-operator-metrics.daos-system.svc
        ca:
          secret: {name: daos-operator-metrics-cert, key: ca.crt}
```

The operator picks up a renewed certificate without a restart. `metrics.secure=false`
serves plain HTTP with no authorization, for a cluster where the pod network is trusted.

The CSI controller's Service `daos-csi-controller-metrics` (`csi.metrics.enabled`) is
labelled `app.kubernetes.io/name: daos-csi`, `app.kubernetes.io/component: controller-metrics`
and serves plain HTTP.

### An S3 key stays locked after its gateway is killed

A versitygw gateway takes a lock in DAOS for each key it overwrites or deletes, and the
lock has no expiry. A gateway killed at that moment (SIGKILL, a crash, a node losing
power) leaves the lock behind: every later `PUT` and `DELETE` of that key waits until the
client times out, and starting the gateway again does not help. Reads of the key and
writes to other keys are not affected.

An operator removes the lock by hand, with the gateway's own command. Set the names for
your `S3Service`, its gateway pod and the pool, and define the function the steps use. It
runs the command with the fabric address the running gateway uses: with
`spec.client.fabricSubnet` set, a plain `kubectl exec` does not have that address, and on
a node with several addresses the command can hang.

```bash
NS=<namespace>; SVC=<s3service>; BUCKET=<bucket>
POOL=<pool>      # the DaosPool's name, or spec.label on an external pool
kubectl -n $NS get pod -l app.kubernetes.io/instance=$SVC -o wide
POD=<gateway-pod>

vgw_lock() {
  kubectl -n $NS exec $POD -c versitygw -- bash -c '
    for p in /proc/[0-9]*; do
      [ "$(cat $p/comm 2>/dev/null)" = versitygw ] || continue
      while IFS= read -r -d "" e; do
        case $e in D_INTERFACE=*|D_DOMAIN=*) export "$e";; esac
      done < $p/environ
    done
    exec versitygw daos --pool "$0" lock "$@"' $POOL "$@"
}
```

If the DaosSystem sets `spec.systemName`, add `--system <name>` after `--pool "$0"`.

1. **List the locks.** They are named by the SHA-256 of the key, not by the key.

   ```bash
   vgw_lock list --bucket $BUCKET
   ```

2. **Make sure the gateway that took the lock is gone.** A normal write holds a lock for
   a moment too, and removing the lock of a live gateway can lose a write. Do not go by
   `host` and `pid`: the gateway uses the host network, so `host` is the node, and `pid`
   is counted inside the pod, so a new pod often has the same one. Compare the lock's
   `acquired_at` with the start of the gateway now running on that node, if there is one.
   A lock older than that start belongs to an earlier gateway. Check on the node that no
   earlier `versitygw` process is left: a force-deleted pod disappears from the API before
   its processes are known to have stopped.

   ```bash
   kubectl -n $NS get pod $POD \
     -o jsonpath='{.status.containerStatuses[?(@.name=="versitygw")].state.running.startedAt}'
   ```

3. **Stop the writers of that key, then restart the gateway container in every gateway
   pod of the service.** A `PUT` that timed out at the client is still waiting inside the
   gateway, and it is stored the moment the lock goes; the restart drops it. **Do not
   delete the pod or roll the Deployment for this** unless `spec.iam.claimName` or an
   external IAM is set: otherwise the S3 users and keys live in the pod and are lost with
   it. This ends the gateway process and lets the kubelet start it again in the same pod
   (S3 requests to it fail meanwhile):

   ```bash
   kubectl -n $NS exec $POD -c versitygw -- bash -c '
     for p in /proc/[0-9]*; do
       [ "$(cat $p/comm 2>/dev/null)" = versitygw ] && kill -TERM ${p#/proc/}
     done; true'
   ```

   Go on when the `startedAt` of step 2 has changed and the pod is Ready again.

4. **Check that the owner is still the same, and remove the lock.** `--owner` takes the
   `owner` string exactly as printed; `--key-hash <hash>` works in place of `--key`. It
   refuses when the owner has changed or `--confirm-stopped` is missing.

   ```bash
   vgw_lock inspect --bucket $BUCKET --key <key>
   vgw_lock recover --bucket $BUCKET --key <key> --owner '<owner>' --confirm-stopped
   ```

Measured on the CI cluster (three ranks, one gateway, 16 keys being overwritten all the
time): deleting the gateway pod left no lock in 10 tries, nor did deleting it with
`--force --grace-period=0` in 10 more; killing the process with SIGKILL left 2 to 10
locks in 6 of 7. Every key read back whole each time. Removing a lock without step 3 did
store a `PUT` that had already failed at the client. The steps above were run with
`fabricSubnet` set, two addresses on the fabric interface and the S3 users kept in the
pod: a non-root user's key still worked afterwards, and it was gone after a pod
replacement. Not tested: a node losing power, and several gateways.

### A pool someone else manages

`spec.external: true` makes a DaosPool a read-only view of a pool that is
managed elsewhere: by the storage appliance's own console on a DAOS system the
DaosSystem attaches to with `spec.externalMsReplicas`, or by hand with `dmg`.

```yaml
apiVersion: daos.gluesys.com/v1alpha1
kind: DaosPool
metadata: {name: shared}
spec:
  systemRef: daos
  external: true
  label: Shared_Pool1   # the DAOS label, when it is not a Kubernetes name; default metadata.name (external only)
```

| The operator still | It never |
|---|---|
| mirrors `dmg pool query` into status: uuid, state, space, `SpaceLow` and the PVC events | creates the pool (`ExternalPoolNotFound` until it exists) |
| creates, queries and destroys (with approval) `DaosContainer`s in it, and serves CSI volumes from them | extends it, writes its ACL or sets a property back (`reintegration`, `self_heal`) |
| compares `spec.size` and `spec.ranks`, when given, and reports a difference on `SpecMismatch` | destroys it: deleting the DaosPool releases it, and `destroy-approved` is refused with `DestroyRefused` |

`acl`, `properties`, `redundancyFactor`, `memRatioPercent`, `profile` and
`kvcache` are refused on an external pool, and `size` is optional. A pool the
operator manages can be handed over by setting `external: true` and dropping those
fields; once the pool has been seen, `external` cannot be turned off again (create
a new DaosPool for a pool the operator should manage). It works on any
DaosSystem, operator-run or external.

Rank operations (`daos.gluesys.com/rank-op`) act on the whole DAOS system, not on
a pool, and stay with whoever runs the engines: do not use them on a system that is
managed elsewhere.

### Pods that run as an account UID and open DAOS directly

File ownership on a CSI volume is numeric: dfuse `--multi-user` keeps the UID and GID of
each entry, so pods sharing a volume across nodes need the same numeric IDs per user, and
neither the driver nor the operator needs LDAP.

Opening a pool is different. `daos_agent` builds the caller's credential from the name
its own `/etc/passwd` gives the caller's UID, and the agent containers do not know the
cluster's accounts. dfuse behind the CSI driver is not affected (it connects as root). A pod
running as an account UID that talks to DAOS itself gets no credential:

- `ioil`: such a pod may not take dfuse's pool handle (dfuse hands it only to its own UID),
  so libioil connects itself; without a credential it quietly leaves the I/O on dfuse.
- `pil4dfs`, `pil4dfs-compat`: they never connect themselves from such a pod and always
  stay on dfuse, with or without a map.
- a libdfs application or the `daos` CLI: the connect fails.

`spec.client.clientUserMap` gives those UIDs names (`credential_config.client_user_map` in
`daos_agent.yml`). The pool and container ACLs then judge the pod by that name, so map each
approved UID to its own least-privilege principal and grant that principal only what it
needs; with no ACL entry the connect is refused and the pod falls back to dfuse.

```yaml
spec:
  client:
    clientUserMap:
      "1001": {user: alice, group: hpc, groups: [proj-a]}
```

```sh
daos pool update-acl <pool> -e A::alice@:r
daos cont update-acl <pool> <cont> -e A::alice@:rw
```

Do not map UIDs to `root`, and do not put a privileged name under `default`: a pool the
operator creates is owned by `root@`, so such a mapping gives every matching UID owner access
to all of its data and bypasses per-account ACLs. Leave `default` unset (unlisted UIDs stay
on dfuse, where file permissions still apply) or point it at a principal no ACL grants.

Measured on the CI lane (Tier 1 case 15, dfuse `--multi-user`): a UID-1001 `ioil` pod reads
through dfuse without a map, is intercepted with `1001` mapped to a principal the ACL grants
(`root` on that throwaway test pool), and falls back again with `default` mapped to `nobody`,
which no ACL grants. UIDs the agent can resolve itself never use the map. The client agent DaemonSet rolls on a change; CSI node plugin pods read the new map
only when they are recreated.

Where the nodes already resolve the accounts through sssd (LDAP, AD), the node agents can
ask it instead of keeping a map: `spec.clientAgent.hostSSSD: true` mounts the node's
`/var/lib/sss/pipes` read-only into the agent DaemonSet, and the agent image's sssd NSS
module (no daemon in the pod) gets user, primary group and supplementary groups from the
node's sssd. The principals are then the directory's own names, so the ACLs read as on a
host client:

```yaml
spec:
  clientAgent:
    enabled: true
    hostSSSD: true
```

```sh
daos pool update-acl <pool> -e A::alice@:r
```

It needs the `daos-agent` image `2.8.0-20261218-gc2017a05` or later (the module is in the image
from then on; with an older image the mount changes nothing). A node without sssd still
runs its agent: lookups there end at once and only the image's own accounts resolve.
Only the UIDs the node's sssd knows get a name: an account that exists only in the
node's `/etc/passwd` is not seen (the agent reads its image's files, not the node's), so
such a client gets no credential (`-1025`) unless `clientUserMap` lists it, and where a
local account shares its UID with a directory account the directory's name wins. A UID sssd
resolves never uses `clientUserMap`; the two can be combined for UIDs the directory does
not hold. The mount is only on the node agents: the agents beside the operator's Jobs, S3
gateways and CSI node plugin serve root clients. Turning it on or off rolls the agent
DaemonSet: clients that hold a pool connection keep running, and one that connects while
its node's agent restarts fails and has to retry.

## Requirements

- Kubernetes 1.29+ (native sidecars)
- **hostNetwork for every DAOS client.** `daos_agent` hands the client an
  interface name and the servers must reach the client at the address it
  advertises. A pod-network client sits behind the CNI's masquerade, so its
  advertised address does not match its source address and every RPC ends in
  `DER_TIMEDOUT`. A cluster that enforces Pod Security needs a `privileged` exception for these pods.
- **One address per fabric interface, or `spec.client.fabricSubnet`.** The
  client library advertises the *first* IPv4 address of the interface the agent
  names. If that interface also carries an alias (say, to reach another
  system's subnet over the same fabric), the client may advertise the address
  the servers cannot answer: `dmg` works, but volume mounts and `daos` commands
  end in `DER_TIMEDOUT`. Pin the subnet the servers use; each client then
  passes that node's address in it as `D_INTERFACE` (and the interface, or its
  RDMA device for verbs, as `D_DOMAIN`; `fabricDomain` overrides):
  - `spec.client.fabricSubnet` on the DaosSystem covers the operator's `daos`
    Jobs and the S3 gateways.
  - The CSI node plugin takes its flags from the Helm values, not from the CR.
    For a system this release creates, set `system.spec.client.fabricSubnet`
    and upgrade the release: the CR and the CSI both get it. For a system made
    elsewhere, also set `csi.fabricSubnet` and `csi.fabricProvider` (or
    `csi.fabricDomain`) on the release that runs the CSI. Editing only the CR
    leaves the CSI unpinned. Needs daos-csi v0.3.5.
  - Turning it on later pins new mounts only. In `csi.mountMode: pod` a volume
    that is already mounted keeps its mount pod, and with it the address it
    started with, until the volume is unstaged on that node (its last pod there
    goes) and staged again.

  The agent's own config cannot hold an address: DAOS 2.8's agent drops a
  `fabric_ifaces` entry that is not an interface name. Application pods that the
  interception webhook prepares are not covered (the webhook sets their
  environment, not their command, and the address differs per node): on such a
  node keep one address on the fabric interface, or set `D_INTERFACE` and
  `D_DOMAIN` in the pod yourself.
- **On an RDMA fabric** (`ofi+verbs`, `ucx`), clients also need the verbs devices:
  without `/dev/infiniband` the libfabric verbs provider fails to initialise.
- **Hugepages on every server node.** The `kdev` and `file` storage classes do
  not avoid this — DAOS drives all three classes through SPDK.
- **Clocks in sync across server nodes.** DAOS uses a hybrid logical clock. A node
  whose clock drifts is accepted into the system and then blocks aggregation,
  which surfaces much later as `DER_NOSPACE` on a pool that still looks empty.

Per-node facts that differ between hosts (NIC name, device paths) come from node
annotations rather than the chart: `daos.gluesys.com/fabric-iface`,
`daos.gluesys.com/bdev-list`, `daos.gluesys.com/bdev-list-<tier>`.

## What has been measured

On three physical server nodes (32 cores, 62 GB, 100 Gb InfiniBand, one NVMe for
`[wal, meta]` and eight SAS disks for `[data]`) plus one GPU node. A fourth server
node was left out because its InfiniBand link was down:

| | |
|---|---|
| System | 3 ranks, management service replicated 3× |
| Fabric | `ofi+verbs` on IPoIB; raw RDMA 11.4 GB/s between server and client |
| dfuse from the GPU node | 587 MB/s write, 914 MB/s read (1 GiB) |
| CSI volume | 744 MB/s write (1 GiB) |
| HDD data tier | 143 MB/s write, 160 MB/s read, pool of 10 TiB |
| Fault injection | excluding a rank keeps a redundant pool readable and writable; the data survived exclude → rebuild → reintegrate |
| vLLM KV cache | 3840 tokens stored to DAOS, restored after a pod restart |

The same configuration over a 1 GbE management network reached 5 MiB/s and the
KV-cache workload failed outright: the fabric is not an implementation detail.

## Documentation

- [`doc/architecture.html`](doc/architecture.html) — a one-page visual guide for
  developers: how the four reconcilers turn CRs into dmg Jobs, the DaosSystem
  reconcile steps, the approval gates, the repository map and the CI lanes
  *(Korean; open the file in a browser — GitLab and GitHub show it as source)*.
  Regenerate it from `doc/architecture.src.html` with the visual-explainer
  renderer (`node <visual-explainer>/kit/render.mjs doc/architecture.src.html`)
- [`doc/deploy-gpu-k8s.md`](doc/deploy-gpu-k8s.md) — deploying the vLLM KV-cache
  path on common GPU setups, with the traps each one hides
- [`doc/adr/`](doc/adr/) — the decisions behind the deployment, device-binding,
  upgrade and S3-gateway models, with the evidence that approved them. In English,
  except ADR-005; [`doc/adr/README.md`](doc/adr/README.md) says why
- [`doc/testbed-*.md`](doc/) — what was run on real hardware and what broke *(Korean)*
- [`doc/ci-design-2026-10-02.md`](doc/ci-design-2026-10-02.md) — the CI design: a six-VM
  cluster, snapshot-rollback resets, nvme/kdev/mixed profiles, tier
  mapping; [`doc/ci-handoff-2026-10-02.md`](doc/ci-handoff-2026-10-02.md) lists the real
  regressions it must catch *(Korean)*
- [`hack/ci/`](hack/ci/) — the scripts that build and reset that CI cluster
  (`vm-reshape.sh` once, `prep-all.sh`/`cluster-init.sh`/`snapshot.sh` to rebuild the
  base, `rollback.sh` before every run) *(Korean comments)*
- [`doc/design-notes.ko.md`](doc/design-notes.ko.md) — internal design notes per
  feature *(Korean)*

## License

Apache-2.0. DAOS itself is BSD-2-Clause-Patent and is installed from the
[upstream packages](https://packages.daos.io/); the runtime images in this
project are stock DAOS 2.8 RPMs on a Rocky 9 base.
