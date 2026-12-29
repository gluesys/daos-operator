<!-- SPDX-License-Identifier: Apache-2.0 -->
<!-- Copyright 2026 Gluesys Co., Ltd. -->

# Deploying on a GPU Kubernetes cluster — vLLM KV cache on DAOS

How to make LMCache store the KV cache vLLM produces in a DAOS container. When the
same prompt comes back, the cache is restored from DAOS **even after the pod
restarted** (§6 verifies exactly that).

One `helm install` brings up the operator, the CSI driver, the S3 gateway and the
vLLM reference workload together.

> **The vLLM part is a reference workload for PoCs, demos and tests**, not a way to
> run inference in production. Serving belongs to the stack that owns it (KServe,
> llm-d, Dynamo, ...). What that stack must do to use the DAOS KV cache is the
> [integration contract](serving-integration.md). What has been verified, and where,
> is in [compatibility.md](compatibility.md).

```
                    ┌─────────────── GPU node ───────────────┐
     prompt ──▶ vLLM(hostNetwork) ──▶ LMCache ──▶ lmcache-daos ──libdfs──┐
                    │      ▲                                 │          │
                    │      └── daos_agent (DaemonSet, one per node)     │
                    └─────────────────────────────────────────┘         ▼
                                                            DAOS container (kvlmc)
                                                                in a DaosPool
```

---

## 1. Prerequisites

| Item | Requirement | Check |
|---|---|---|
| Kubernetes | **1.29 or later** (native sidecars) | `kubectl version` |
| DAOS | one 2.8 system (external, or pod servers run by the operator) | `kubectl get daossystem` |
| GPU | NVIDIA GPU + driver on the node, `nvidia.com/gpu` advertised | `kubectl get nodes -o custom-columns=N:.metadata.name,GPU:.status.capacity.nvidia\.com/gpu` |
| Image store | the serving image is **~10 GB on disk**; the node's container store needs that much free | `df -h` (§5.2) |
| Model | keep the HF cache on the node and mount it by hostPath (offline), or use a PVC | |

> **Why hostNetwork.** daos_agent hands the client the interface names it sees, and
> the DAOS servers must be able to **reach back at the address the client
> announced**. A client on the pod network sits behind the CNI's masquerade
> (flannel's `-s 10.244.0.0/16 -j MASQUERADE`, for instance), so the announced
> address and the real source address disagree and every RPC ends in
> `crt_proto_query() ... DER_TIMEDOUT`. **We measured this, and cross-node access
> to the same system works when the client is on hostNetwork.** The CSI node plugin
> and the S3 gateway are on hostNetwork for the same reason.

### 1a. Storage nodes, when the operator runs the DAOS servers

These stopped a fresh install on a GPU cluster (moon, 2026-11-13) without an error that
said why. The node annotation `daos.gluesys.com/hostprep-status` lists the ones hostprep
sees under `warnings`.

| Item | Requirement | Symptom when missed |
|---|---|---|
| NVMe for DAOS | no filesystem or partition-table signature left on it: `wipefs -a /dev/nvmeXn1` (destroys what was there) | `bindNvme: true` binds nothing (`bound=0`): SPDK skips a disk it thinks is in use |
| Hugepages | after `vm.nr_hugepages` is raised (hostprep raises it to `nrHugepages`), **restart the kubelet** once | server pods Pending with `Insufficient hugepages-2Mi`: the kubelet counts hugepages only at start |
| THP | `transparent_hugepage=never` (kernel command line, or `hostPrep.disableTHP: true`) | daos_server exits with `code = 623` |
| Two engines per node | every entry of `spec.engines` lists its own devices in `bdevList`. An empty list means every device found on the node, for each engine | the operator refuses the configuration: `engines 0 and 1 both get device ...` in `status.nodeConfigs`. Operator v0.3.9 and older: server pods crash-loop with `code = 713` |
| Device classes on a node | `bdevClass: nvme` for every engine. An `nvme` engine next to a `kdev` or `file` engine on the same node is not supported | `dmg storage query usage` crashes daos_server, and when the nvme engine dies the other engine takes hold of its NVMe devices |
| MD-on-SSD pool size | `memRatioPercent` (e.g. 10) on a pool bigger than the RAM tier can hold at mem-ratio 100 | `dmg pool create` fails with `DER_NOSPACE` |

---

## 2. GPU runtime — the common setups

For a vLLM pod to get a GPU you need (a) a device plugin advertising
`nvidia.com/gpu` and (b) a runtime that injects the driver into the container.
Depending on the environment, both may already be in place.

### 2.1 NVIDIA GPU Operator (the most common · recommended)

The most widely used option on on-premises clusters. It installs the driver, the
toolkit, the device plugin and the RuntimeClass in one go.

```bash
helm repo add nvidia https://nvidia.github.io/gpu-operator && helm repo update
helm install gpu-operator nvidia/gpu-operator -n gpu-operator --create-namespace \
  --set driver.enabled=true          # false if the node already has the driver
```

Check:
```bash
kubectl get runtimeclass                     # nvidia must be there
kubectl get nodes -o jsonpath='{range .items[*]}{.metadata.name}={.status.capacity.nvidia\.com/gpu}{"\n"}{end}'
```

**The toolkit DaemonSet restarts CRI-O.** It does that every time it starts. That is harmless where
a CRI-O restart leaves running containers alone. Where it kills them, it kills the toolkit pod
too, and the pod loops in CrashLoopBackOff, taking every other pod on the node (DAOS engines
included) down with it each time. That happens when the conmon processes live in
`crio.service`'s own cgroup: `cgroup_manager = "cgroupfs"` on cgroup v1, as on EL8 (lane A,
2026-11-17). Check with `systemd-cgls -u crio.service`: if conmon is listed there, install
nvidia-container-toolkit on the host as in §2.2 and give the operator `--set toolkit.enabled=false`.
Driver, device plugin, RuntimeClass and validators still come from the GPU Operator
(compatibility.md note F).

What to put in values:
```yaml
runtimeClassName: nvidia
nodeSelector: {"nvidia.com/gpu.present": "true"}     # label the GPU Operator adds
tolerations: [{key: nvidia.com/gpu, operator: Exists, effect: NoSchedule}]
```

### 2.2 Device plugin alone + nvidia-container-toolkit (the setup verified here)

For nodes whose driver you manage yourself. **CRI-O has one trap** (§5.1).

```bash
# on the node (GPU nodes only)
dnf install -y nvidia-container-toolkit
nvidia-ctk runtime configure --runtime=crio     # --runtime=containerd for containerd
systemctl restart crio                          # or containerd

# in the cluster
kubectl apply -f - <<'YAML'
apiVersion: node.k8s.io/v1
kind: RuntimeClass
metadata: {name: nvidia}
handler: nvidia
YAML
kubectl create -f https://raw.githubusercontent.com/NVIDIA/k8s-device-plugin/v0.17.1/deployments/static/nvidia-device-plugin.yml
```

Run the device plugin DaemonSet with `runtimeClassName: nvidia` — that is what lets
it see NVML. Keep the default `DEVICE_LIST_STRATEGY=envvar` strategy; on CRI-O,
avoid `cdi-cri` / `cdi-annotations` because of §5.1.

### 2.3 Managed Kubernetes (EKS · GKE · AKS) — not targeted

This project targets on-premises GPU clusters next to their DAOS servers. A managed
cluster could only reach an external DAOS as a client, usually over plain TCP and a WAN
or VPN link, where a KV cache loses most of its point; nobody runs or checks it
(compatibility.md). If you try anyway, the client pods need `hostNetwork` and
`hostPath`, so a cluster that enforces Pod Security needs the namespace labelled
`pod-security.kubernetes.io/enforce: privileged`.

### 2.4 Other accelerators — `accelerator`

`vllm.services[].accelerator` sets the device resource and the KV connector
together. Each default can be overridden on its own.

| `accelerator` | Resource | `kvConnector` | Also |
|---|---|---|---|
| `nvidia` (default) | `nvidia.com/gpu` | `LMCacheConnectorV1` | `--gpu-memory-utilization`, `VLLM_USE_FLASHINFER_SAMPLER=0` |
| `rbln` | `rebellions.ai/npu` | `RBLNLMCacheConnectorV1` | neither of those |
| `custom` | `acceleratorResource` (required) | `kvConnector` (required) | — |

`acceleratorCount` is the device count (`gpus` is still accepted) and
`command` replaces `python3.12 -m vllm.entrypoints.openai.api_server` when the
image's Python differs.

**Rebellions NPU (`rbln`) — rendered, not yet run on hardware.** vllm-rbln is a
vLLM platform plugin, not a fork, so the image is the RBLN stack (vllm-rbln,
rebel-compiler, optimum-rbln, torch-rbln) with the DAOS client and lmcache-daos
added; the `vllm-lmcache-daos` image does not work there.

- KV offload is official from the RBLN SDK 2026.10.16 (vllm-rbln **0.12.0**, built on
  vLLM 0.30.0). `RBLNLMCacheConnectorV1` lives in `lmcache-rbln 0.12.0`, installed with
  `vllm-rbln[kv_connectors]` from `pypi.rbln.ai` (an account is needed; not on PyPI).
- lmcache-rbln 0.12.0 depends on **stock LMCache 0.5.4** (vllm-rbln v0.12.0 `uv.lock`; the
  wheel hashes match PyPI). Every LMCache module lmcache-daos uses — plugin loading,
  `RemoteConnector`, `RemoteBackend`, `RemoteMetadata`, naive serde, `LocalCPUBackend` — is
  identical between 0.5.4 and 0.5.5, and `remote_storage_plugins` (lmcache-daos) is built in
  the same `CreateStorageBackends` call as Rebellions' own RDS storage plugin. lmcache-daos
  therefore plugs in behind it as a `remote_storage_plugins` entry. The lmcache-rbln source
  itself (how it copies NPU KV into LMCache memory objects) is not public: before relying on
  hits, check that cache-hit answers match a run without LMCache (ask the same question
  about a long document twice, with `lmcacheCpuGB: 0` so the hit comes from DAOS) — that is
  how the LMCache 0.5.5 half-copy bug on NVIDIA showed up.
- The chart passes `--model-impl=vllm` for `rbln` (the connector is not imported on the
  `transformers` path; override with `modelImpl`). Rebellions recommends an LMCache chunk
  equal to `--block-size`: set `lmcacheChunkSize`. `PYTHONHASHSEED` is already fixed and
  LMCache's layerwise mode (unsupported on RBLN) is off by default.
- The DAOS path goes through host memory: LMCache hands remote backends host buffers, NPU →
  host → DAOS over RDMA, as on NVIDIA. There is no NPU-direct path to DAOS today. RBLN's
  direct paths are RDS (NPU ↔ **local** NVMe over PCIe P2P, index in memory, gone on restart)
  and nixl-rbln (NPU ↔ NPU over RoCE for P/D disaggregation); neither targets remote storage.
  Start with the CPU tier + DAOS, add RDS (`LMCACHE_STORAGE_PLUGINS=RDSBackend`) as a local
  tier only after that measures right — how lmcache-rbln orders RDS and DAOS lookups is not
  documented.
- The NPUs come in through the RBLN device plugin's CDI injection, so leave
  `runtimeClassName` unset. Older RBLN device plugins advertise `rebellions.ai/ATOM`; set
  `acceleratorResource` to whatever `kubectl describe node` lists. LMCache's multiprocess
  mode has no RBLN connector, so only the in-process path applies.

---

## 3. Preparing the DAOS side

### 3.1 System, pool and KV container

```bash
kubectl get daossystem                      # is it Ready
kubectl apply -f - <<'YAML'
apiVersion: daos.gluesys.com/v1alpha1
kind: DaosPool
metadata: {name: kvpool}
spec: {systemRef: <DaosSystem name>, size: 100Gi, redundancyFactor: 0}
---
apiVersion: daos.gluesys.com/v1alpha1
kind: DaosContainer
metadata: {name: kvlmc, namespace: daos-system}
spec:
  poolRef: kvpool
  type: POSIX
  chunkSize: 4194304        # 4 MiB -- most of lmcache-daos performance is decided here
  fileOclass: SX            # use replication (RP_2GX etc.) with two or more nodes
  dirOclass: S1
  redundancyFactor: 0
YAML
```

The 1 MiB default `chunkSize` costs an RPC per chunk and drops read throughput
badly. **Use 4 MiB.**

### 3.1a A cache that survives a storage node reboot -- `profile: kvcache`

The pool above stalls requests when a storage node goes down. For a cache that
should instead *miss* (or be served degraded) while a node reboots, use the
kvcache profile together with lmcache-daos's rank guard:

```bash
kubectl apply -f - <<'YAML'
apiVersion: daos.gluesys.com/v1alpha1
kind: DaosPool
metadata: {name: kvc}
spec:
  systemRef: <DaosSystem name>
  size: 100Gi
  profile: kvcache
  kvcache: {redundancy: none}   # or ec: rd_fac 1, needs >= 3 fault domains, 1.5x space
---
apiVersion: daos.gluesys.com/v1alpha1
kind: DaosContainer
metadata: {name: kv, namespace: daos-system}
spec: {poolRef: kvc, type: PYTHON}   # any non-POSIX layout: the rank guard uses the object API, not DFS
YAML
```

and in the vLLM service values `rankGuard: {enabled: true, oclass: S1}` (`EC_2P1G1`
for `redundancy: ec`), with `capacityGB` at a third of the pool or less.

| | `redundancy: none` | `redundancy: ec` |
|---|---|---|
| pool | rd_fac 0; the operator pins `self_heal:none` | rd_fac 1, DAOS default self_heal |
| node down 240 s, measured | that node's blocks miss (TTFT at recompute), back at once on rejoin; with `relocate` (default), hits again within 15 s of the stop | hits kept (degraded), ~80 s of recompute-speed misses right after the stop, rebuild, then `dmg pool reintegrate` |
| while a node is down | no new pool connect; punched/overwritten space is not reclaimed | both work |

`rankGuard.relocate` (S1 / `redundancy: none` only, on by default in charts after 0.1.7; set it to
`false` to turn it off) stores the keys
of a down rank on another rank's bucket and reads them back from there, during the outage and
after it. Lane A, 240 s outage: repeat TTFT p50 0.18 s throughout instead of 0.7 s, no change
in healthy TTFT, no failed request; a few writes may be dropped with DER_NOSPACE in the ~10 s
after the rank rejoins. It needs vllm-lmcache-daos 0.30.0-0.5.5-20261021.2 or later.

From vllm-lmcache-daos 0.30.0-0.5.5-20261025.2 the guard also watches the free space of each
bucket's target (every `spacePoll` s, default 10). It evicts the keys of a target below
`evictAt` (0.30) of free space, refuses relocated writes below `admitNewAt` (0.15) and every
write below `admitAllAt` (0.05), holds punches while a rank of an S1 pool is down, and caps
what is relocated for one down rank at `relocateBudgetGB` (a quarter of `capacityGB`). The
victim order is S3-FIFO (`eviction: lru` for the old order). Lane A, 20-minute outage:
DER_NOSPACE 889 → 3, outage hits kept, no failed request. The chart passes these keys only
when they are set; the defaults are in parentheses. `spacePoll: 0` turns the space checks off.

`lmcacheCpuGB` sets LMCache's CPU tier in front of DAOS. Unset, LMCache's own default applies
(on, 5 GB per process), so most repeat hits come from host memory and DAOS serves what does not
fit. `0` turns the tier off and every hit is read from DAOS (lane A needle test 2026-10-26:
97.5 % correct, hit TTFT p50 0.244 s with Qwen2.5-1.5B).

`reuseStats: <seconds>` makes lmcache-daos log one `DAOS reuse stats {...}` JSON line that often:
writes, hits and misses with bytes, and the misses on chunks it had evicted with the time since
eviction -- each one a hit a lower tier (HDD pool, S3) would have served. Turn it on in a PoC or
a real service before deciding on tiering; lmcache-daos `doc/REUSE-STATS.md` says how to read it.
It needs vllm-lmcache-daos 0.30.0-0.5.5-20261028 or later; older images ignore it.

**The guard's object path is slower than the POSIX container of §3.1 for large KV.** With
`redundancy: none` (oclass S1) each key sits on one target, and it is copied through a private
buffer once more. With
Qwen3.8-27B (about 250 KB of KV per token, 7.8 GB for a 32K prompt) on two IB 100G ranks it
read at 0.9-1.1 GB/s against 7.3 GB/s for a POSIX SX container with 4 MiB chunks, so the
storage hit was 7x slower (moon, 2026-11-13). The guard buys hits that survive a storage node
reboot; when per-request KV is gigabytes and the cluster can afford recompute during an outage,
use the §3.1 container instead.

Measurements and reasoning: FlexA Hub `1f09478a` §2.7-2.9, §2.13, §5; moon: `3ee2473f` §3.3, §4.3.

### 3.2 Installing the client agent on the GPU nodes

Run one daos_agent per GPU node and expose its socket through a hostPath. Serving
pods only need to mount that socket.

```yaml
# DaosSystem spec
clientAgent:
  enabled: true
  nodeSelector: {"nvidia.com/gpu.present": "true"}   # GPU nodes
  # hostSocketDir: /var/run/daos-operator/agent/<DaosSystem name>   # default; several systems can coexist
  # hostNetwork: true                                # default. Leave it alone
client:
  includeFabricIfaces: ["ens18"]   # the fabric interface names the servers use
```

```bash
kubectl get daossystem <name> -o jsonpath='{.status.conditions[?(@.type=="ClientAgent")].message}{"\n"}'
# "N node agent(s), host network; clients mount hostPath ... as /var/run/daos_agent"
```

Leave `includeFabricIfaces` empty and the agent's fabric scan will offer the
**CNI interfaces (cni0, flannel.1)** as candidates, after which the client cannot
reach the engines. Name the interfaces the engines use.

---

## 4. Install

```bash
helm install daos daos-operator/charts/daos-operator -n daos-system --create-namespace -f my-values.yaml
```

Use vllm-lmcache-daos 0.30.0-0.5.5-20261025 or later. Earlier images carry an LMCache 0.5.5 bug
with vLLM 0.30's fused K/V layout: only the first half of each 256-token chunk is stored and
restored, so a cache hit can return a wrong answer (lane A needle test: 55 % correct on hits,
97.5 % with the patched image, the same as without LMCache). daos-images README has the details.

`my-values.yaml` (for a GPU Operator environment):

```yaml
vllm:
  services:
    - name: vllm-daos
      image: <your-registry>/vllm-lmcache-daos:0.30.0-0.5.5   # built from github.com/gluesys/daos-images, fused K/V patch included
      poolRef: kvpool
      containerRef: kvlmc
      systemName: daos_k8s                       # DaosSystem spec.systemName
      agentSocketHostPath: /var/run/daos-operator/agent/daos-k8s   # spec.clientAgent socket dir (<DaosSystem name>)
      model:
        path: /data/hf_cache/hub/models--meta-llama--Llama-3.1-8B-Instruct/snapshots/<hash>
        servedName: llama31-8b
        cacheHostPath: /mnt/nvme/hf_cache        # the node's HF cache -> /data/hf_cache
      port: 8100                                 # hostNetwork: a free port on the node
      gpus: 1
      gpuMemoryUtilization: "0.90"
      maxModelLen: 16384
      runtimeClassName: nvidia
      nodeSelector: {"nvidia.com/gpu.present": "true"}
      tolerations: [{key: nvidia.com/gpu, operator: Exists, effect: NoSchedule}]
      resources: {requests: {cpu: "8", memory: 32Gi}}
```

To keep the model in a PVC instead of a hostPath, drop `model.cacheHostPath`, set
`HF_HOME` through `extraEnv` and attach the PVC yourself — the chart only renders
the hostPath form today.

---

## 5. Traps, per environment (all measured)

### 5.1 CRI-O ignores `cdi.k8s.io/*` annotations — when you wire CDI by hand

Write the CDI spec (`/etc/cdi/nvidia.yaml`), annotate the pod with
`cdi.k8s.io/gpu: nvidia.com/gpu=all`, and neither `/dev/nvidia*` nor NVML shows up
— the crio log holds no trace of CDI being processed at all. The device plugin then
CrashLoops with `CDI --device-list-strategy options are only supported on
NVML-based systems`.
→ Use the **nvidia runtime handler + RuntimeClass** and run the device plugin with
the `envvar` strategy (§2.2).

**This applies to the hand-wired setup of §2.2, not to the GPU Operator.** Measured
on 2026-10-01 (CRI-O 1.31.5, the same version, Rocky 10.2, H100 NVL): the GPU
Operator's device plugin runs with `DEVICE_LIST_STRATEGY=cdi-annotations,cdi-cri`
and `CDI_ENABLED=true` and it works — a pod that names no `runtimeClassName` at all
gets the GPU. Its toolkit container installs the CDI specs and the runtime drop-in
that a hand-wired setup has to get right itself. So the difference is not CRI-O; it
is who did the wiring.

### 5.2 The serving image fills up the node disk

It is ~10 GB on disk. If the root partition is small and shared with another
container runtime (podman, say), the pull can trip the `disk-pressure` taint, after
which nothing schedules on the node and the kubelet image GC **starts deleting other
images.**

When moving to a bigger disk, **move CRI-O alone**:
```toml
# /etc/crio/crio.conf.d/98-storage.toml
[crio]
root = "/mnt/nvme/crio"
runroot = "/run/crio"
```
Moving podman's graphroot instead does not work — podman's database stores an
absolute path per container, so containers fail to start with `database
configuration mismatch`. Separating CRI-O also removes the risk of the kubelet GC
touching another runtime's images.

### 5.3 The image ships no CUDA toolchain

The flashinfer sampler tries to JIT-compile a kernel, fails with `Could not find
nvcc` and **takes the whole engine startup down with it.** The chart sets
`VLLM_USE_FLASHINFER_SAMPLER=0` by default (no measurable cost on sm_86; only
sampling moves to the PyTorch path).

### 5.4 hostNetwork means the port is shared with the node

The default is 8100. Change `port:` if the node already uses it. Two services on one
node need different ports.

### 5.5 The per-node agent and its socket

The socket lives on a hostPath, so **a socket file left behind by a previous agent
can block the new one** (`Configured dRPC socket file is already in use`). The
operator adds an initContainer that cleans up before start — build your own
DaemonSet and you have to do the same.

### 5.6 Hybrid-attention models need LMCache MP mode

Qwen3.5 / Qwen3.8 mix linear (GDN) and full attention. With the in-process
`LMCacheConnectorV1` the chart renders, vLLM fails at start with `Failed to promote local
KV cache specs to one unified type`: the connector does not support the hybrid KV
manager. They run only with LMCache's multi-process mode (`LMCacheMPConnector`, which
supports it). Set `lmcacheMode: mp` on the service: the chart then runs the LMCache MP
server (`lmcache_daos.mp.server`, DAOS as its L2 through libdfs) and vLLM with
`LMCacheMPConnector` in one container, and takes the server settings from `mp:`
(`values.yaml` has the full example). The MP adapter reads a POSIX container through DFS,
so it does not combine with the rank guard. What it took on A100 (moon, 2026-11-13, Hub
`3ee2473f` §3.3):

- the MP server in the same container (the chart does this, on `127.0.0.1`),
- `--chunk-size` a multiple of vLLM's block for the model (784 tokens for Qwen3.8),
- prefix caching **on** (the mamba state snapshots LMCache needs exist only then),
- an L1 that holds a whole request with room to spare: a 784-token block is 196 MiB, so a
  32K prompt is 7.8 GB; 6 GB failed to store it (`short by 9 blocks`) and 14 GB was what
  ran,
- `--attention-backend=TRITON_ATTN` (FlashInfer needs nvcc, the same cause as §5.3) and, on SM80,
  `--kv-cache-dtype=bfloat16` (Triton has no FP8 KV there).

### 5.7 A privileged pod sees every GPU

With `rdma: true` and no `rdmaResource` the vLLM pod runs privileged so it can open
`/dev/infiniband` (on a tcp system it is not privileged), and a privileged container sees all
GPUs of the node. With a device plugin that passes the
allocation through CDI (`NVIDIA_VISIBLE_DEVICES=void` in the container), the process
cannot tell which GPU it was given and may start on another pod's (moon, 2026-11-13). Use
an RDMA shared device plugin and set `rdmaResource` (see the RDMA section below): the pod is
no longer privileged and sees only its allocated GPU.

---

## 6. Verification

```bash
POD=$(kubectl -n daos-system get pod -l app=vllm-daos -o name | head -1)
NODE=$(kubectl -n daos-system get $POD -o jsonpath='{.spec.nodeName}')

# 1) did the connector attach
kubectl -n daos-system logs $POD | grep -E "Creating connector|DaosConnector"
#   Creating connector for URL: plugin://daos/kvpool/kvlmc?sys=daos_k8s

# 2) cold: send one request and confirm the store
curl -s -X POST http://<node IP>:8100/v1/completions -H 'Content-Type: application/json' \
  -d '{"model":"llama31-8b","prompt":"'"$(python3 -c 'print("DAOS is an object store. "*120)')"'","max_tokens":16,"temperature":0}' >/dev/null
kubectl -n daos-system logs $POD | grep "Stored"
#   Stored 1024 out of total 1024 tokens. size: 0.1250 GB
kubectl get daospool kvpool -o jsonpath='used={.status.usedPercent}%{"\n"}'

# 3) throw away the local cache, send the same prompt -- is it restored from DAOS (the point)
kubectl -n daos-system rollout restart deploy/vllm-daos
#   (once it is ready, send the same request again)
kubectl -n daos-system logs $POD | grep -E "hit tokens|Retrieved"
#   LMCache hit tokens: 1024
#   Retrieved 1024 out of 1024 required tokens
```

If step 3 passes, the KV cache lives in DAOS, outside the GPU node.

---

## 7. Troubleshooting

| Symptom | Cause | Fix |
|---|---|---|
| `crt_proto_query() ... DER_TIMEDOUT` | client on the pod network (masquerade) | put the pod on `hostNetwork: true` |
| `daos_init failed: rc=-1011` | the agent is not up, or its socket is a ghost | `kubectl logs <agent pod>`, §5.5 |
| agent says `socket file is already in use` | an old socket on the hostPath | clean it in an initContainer (the operator does) |
| device plugin CrashLoop, `only supported on NVML-based systems` | CDI annotations do nothing | RuntimeClass nvidia + `envvar` strategy (§5.1) |
| `Could not find nvcc` | no CUDA toolchain in the image | `VLLM_USE_FLASHINFER_SAMPLER=0` (chart default) |
| pod `Pending`, node has `disk-pressure` | the 10 GB image does not fit | move the CRI-O store to a bigger disk (§5.2) |
| `ImagePullBackOff` 403 | internal registry authentication | add an `imagePullSecret` in that namespace |
| reads are slow | the container's default 1 MiB `chunkSize` | recreate it with 4 MiB (§3.1) |

---

## 8. What was verified

Moved to [compatibility.md](compatibility.md). Each combination there carries a date and the
evidence. That includes the A6000 / CRI-O setup this guide was written on and the GPU
Operator + 400G RoCE run of 2026-10-01, and moon on containerd 2.2.1 (2026-11-13). The
paths that are unverified, unsupported or not targeted are listed there too: the GPU Operator managing
the NIC driver, the pod-network agent over RDMA, GPU schedulers, and managed Kubernetes.

## When the fabric is RDMA (ofi+verbs, ucx)

If the DAOS system runs an RDMA provider, **the client pod has to see the verbs
devices directly.** Without `/dev/infiniband`, libfabric's verbs provider fails to
initialize (a fatal `na_ofi_provider_check`) and the connector never comes up. It is
a requirement that stays hidden over tcp, so you meet it the moment you switch
fabrics.

In the chart, give the workload `rdma: true`:

```yaml
vllm:
  services:
    - name: vllm-daos
      rdma: true          # mounts /dev/infiniband + privileged
      ...
```

The CSI node plugin and the S3 gateway are under the same condition (both already
mount `/dev` and run privileged).

**On a cluster with an RDMA device plugin, ask for the resource instead** — the
plugin injects the verbs devices the container needs, so the pod drops both the
hostPath and `privileged`:

```yaml
vllm:
  services:
    - name: vllm-daos
      rdmaResource: rdma/rdma_shared_device_a   # from the device plugin
      ...
```

which renders `IPC_LOCK` and the resource request in place of `privileged` and the
`/dev/infiniband` mount. `rdmaResource` wins when both it and `rdma` are set.

Verified on 2026-10-01 (H100 NVL, 400G RoCE, NVIDIA Network Operator 26.4.2 with
`ofedDriver.deploy=false` because the host already carries DOCA-OFED, and
`rdmaSharedDevicePlugin.deploy=true`): a pod holding only
`rdma/rdma_shared_device_a: 1` and `IPC_LOCK` saw `rdma_cm umad0 uverbs0`, listed
the DAOS pools, and moved data at **2777 MB/s write / 12162 MB/s read** over a
64 MiB round trip — the same speed as the privileged path. It also took
`nvidia.com/gpu: 1` at the same time.

Two things to know. The Network Operator chart at 26.7.0 requires
`kubeVersion >= 1.32.0`, so a 1.31 cluster needs **26.4.2**. And do not enable the
operator's OFED driver container on a host that already has vendor OFED installed —
a DAOS node does, since it needs verbs — because the container would take the
kernel modules the running clients are using.

Measured (2026-09-28, 100 Gb IB, 3 ranks on da1~3 + one GPU node):

| Path | 1 GbE management network | IB/verbs |
|---|---|---|
| dfuse write / read (1 GiB) | 5.2 / 10.5 MiB/s | **587 / 914 MB/s** |
| CSI PVC write (1 GiB) | 26 MB/s | **744 MB/s** |
| vLLM 3840-token KV cache | failed | **`Retrieved 3840/3840`** |

**A note on the LMCache connector**: if the first DAOS connection takes more than
3 seconds, the health monitor goes degraded and skips lookup and store entirely. On
a slow path, or a system with many ranks, raise `DAOS_PING_TIMEOUT` to about 15
seconds.
