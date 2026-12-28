#!/usr/bin/env bash
# SPDX-License-Identifier: Apache-2.0
# Copyright 2026 Gluesys Co., Ltd.
#
# Tier 0: 차트를 프로파일(charts/daos-operator/ci/*-values.yaml)마다 렌더해 kubeconform 으로
# K8s 1.29/1.31/1.34 스키마에 대어 본다. 커스텀 리소스(DaosSystem 등)는 건너뛰지 않고 차트의
# CRD 에서 뽑은 JSON 스키마로 검증한다(-strict: 스키마에 없는 키도 실패).
# 설계: doc/ci-design-2026-10-02.md 6절 Tier 0. 필요: helm, kubeconform, python3 + PyYAML.
set -euo pipefail
repo=$(cd "$(dirname "$0")/../.." && pwd)
chart=$repo/charts/daos-operator
out=${OUT:-$repo/dist/chart-schema}
versions=${K8S_VERSIONS:-"1.29.0 1.31.0 1.34.0"}
rm -rf "$out"; mkdir -p "$out/schemas"

# CRD → kubeconform 스키마: <group>/<kind 소문자>_<version>.json
python3 - "$chart/crds" "$out/schemas" <<'PY'
import json, os, sys, glob, yaml
src, dst = sys.argv[1], sys.argv[2]
for f in sorted(glob.glob(os.path.join(src, "*.yaml"))):
    for doc in yaml.safe_load_all(open(f)):
        if not doc or doc.get("kind") != "CustomResourceDefinition":
            continue
        g, kind = doc["spec"]["group"], doc["spec"]["names"]["kind"].lower()
        for v in doc["spec"]["versions"]:
            s = v["schema"]["openAPIV3Schema"]
            os.makedirs(os.path.join(dst, g), exist_ok=True)
            json.dump(s, open(os.path.join(dst, g, f"{kind}_{v['name']}.json"), "w"))
            print(f"schema {g}/{kind}_{v['name']}")
PY

# VolumeSnapshotClass (csi.snapshots) 는 external-snapshotter CRD 라 상류 스키마 모음에 없다.
# 그 CRD(snapshot.storage.k8s.io/v1)의 필수 필드와 deletionPolicy enum 만 옮겨 둔다.
mkdir -p "$out/schemas/snapshot.storage.k8s.io"
cat > "$out/schemas/snapshot.storage.k8s.io/volumesnapshotclass_v1.json" <<'JSON'
{"type": "object", "required": ["driver", "deletionPolicy"],
 "properties": {"apiVersion": {"type": "string"}, "kind": {"type": "string"}, "metadata": {"type": "object"},
  "driver": {"type": "string"}, "deletionPolicy": {"type": "string", "enum": ["Delete", "Retain"]},
  "parameters": {"type": "object", "additionalProperties": {"type": "string"}}},
 "additionalProperties": false}
JSON

fail=0
# values.schema.json 은 values.yaml 에서 생성한다(Artifact Hub 표시, helm 의 타입 검사). 어긋나면 실패.
python3 "$repo/hack/gen-values-schema.py" --check || fail=1
for values in "$chart"/ci/*-values.yaml; do
    name=$(basename "$values" -values.yaml)
    helm template daos-operator "$chart" -n daos-system --include-crds -f "$values" > "$out/$name.yaml"
    for v in $versions; do
        # CustomResourceDefinition 자체는 상류 스키마 모음에 없다(404). CRD 는 controller-gen 이 만들고
        # go-build 잡의 `make manifests` diff 가 지킨다. CRD 로 정의된 리소스는 아래 스키마로 검증한다.
        if ! kubeconform -strict -summary -output text -kubernetes-version "$v" -skip CustomResourceDefinition \
              -schema-location default \
              -schema-location "$out/schemas/{{ .Group }}/{{ .ResourceKind }}_{{ .ResourceAPIVersion }}.json" \
              "$out/$name.yaml" > "$out/$name-$v.txt" 2>&1; then
            echo "FAIL  $name  k8s $v"; sed 's/^/    /' "$out/$name-$v.txt" | grep -v -E '^\s+Summary' | head -20; fail=1
        else
            echo "ok    $name  k8s $v  $(tail -1 "$out/$name-$v.txt")"
        fi
    done
done
# metrics Services carry labels, so a ServiceMonitor can select them (a Service without
# labels cannot be picked by any selector)
svclabels=$(helm template daos-operator "$chart" -n daos-system -f "$chart/ci/csi-values.yaml" \
        --set metrics.enabled=true --set csi.metrics.enabled=true 2>&1 | python3 -c 'import sys, yaml
want = {"daos-operator-metrics": {"app.kubernetes.io/name": "daos-operator", "app.kubernetes.io/component": "metrics"},
        "daos-csi-controller-metrics": {"app.kubernetes.io/name": "daos-csi", "app.kubernetes.io/component": "controller-metrics"}}
got = {d["metadata"]["name"]: d["metadata"].get("labels") or {} for d in yaml.safe_load_all(sys.stdin)
       if d and d.get("kind") == "Service" and d["metadata"]["name"] in want}
bad = [n for n, w in want.items() if n not in got or any(got[n].get(k) != v for k, v in w.items())]
print("ok" if not bad else "bad: %s %s" % (bad, got))' 2>&1)
if [ "$svclabels" = ok ]; then echo "ok    metrics Services carry selectable labels"; else echo "FAIL  metrics Service labels: $svclabels"; fail=1; fi
# metrics.certSecret mounts the Secret and passes --metrics-cert-path; nothing without it, and
# nothing for plain HTTP
metricscert() { helm template daos-operator "$chart" -n daos-system "$@" 2>&1 | python3 -c 'import sys, yaml
dep = [d for d in yaml.safe_load_all(sys.stdin) if d and d.get("kind") == "Deployment" and d["metadata"]["name"] == "daos-operator"][0]["spec"]["template"]["spec"]
c = dep["containers"][0]
arg = [a for a in c["args"] if a.startswith("--metrics-cert-path")]
vol = [v["secret"]["secretName"] for v in dep.get("volumes") or [] if v["name"] == "metrics-certs"]
mnt = [m["mountPath"] for m in c.get("volumeMounts") or [] if m["name"] == "metrics-certs"]
print(" ".join(arg + vol + mnt) or "none")' 2>&1; }
for case in "--set metrics.enabled=true --set metrics.certSecret=mcert|--metrics-cert-path=/metrics-certs mcert /metrics-certs" \
            "--set metrics.enabled=true --set-string metrics.certSecret=123|--metrics-cert-path=/metrics-certs 123 /metrics-certs" \
            "--set metrics.enabled=true|none" \
            "--set metrics.enabled=true --set metrics.secure=false --set metrics.certSecret=mcert|none" \
            "--set metrics.certSecret=mcert|none"; do
    args="${case%%|*}"; want="${case#*|}"; got=$(metricscert $args)
    if [ "$got" = "$want" ]; then echo "ok    metrics certSecret $args -> $want"; else echo "FAIL  metrics certSecret $args: '$got', want '$want'"; fail=1; fi
done
# CSI node update strategy (MR !124 review): an upgrade with --reuse-values keeps the old values,
# which have no nodeUpdateStrategy, and Kubernetes takes maxUnavailable as a number or a percentage.
strategy() {
    helm template daos-operator "$chart" -n daos-system -f "$chart/ci/csi-values.yaml" "$@" 2>&1 |
        python3 -c 'import sys, yaml, json
ds = [d for d in yaml.safe_load_all(sys.stdin) if d and d.get("kind") == "DaemonSet" and "csi" in d["metadata"]["name"]]
print(json.dumps(ds[0]["spec"]["updateStrategy"], sort_keys=True) if ds else "none")' 2>&1
}
check_strategy() {
    want=$1; shift
    got=$(strategy "$@")
    if [ "$got" = "$want" ]; then echo "ok    csi updateStrategy $*"; else echo "FAIL  csi updateStrategy $*: $got, want $want"; fail=1; fi
}
check_strategy '{"rollingUpdate": {"maxUnavailable": 1}, "type": "RollingUpdate"}' --set csi.nodeUpdateStrategy=null
check_strategy '{"rollingUpdate": {"maxUnavailable": "10%"}, "type": "RollingUpdate"}' --set csi.nodeUpdateStrategy.type=RollingUpdate --set-string 'csi.nodeUpdateStrategy.rollingUpdate.maxUnavailable=10%'
check_strategy '{"rollingUpdate": {"maxSurge": 1, "maxUnavailable": 0}, "type": "RollingUpdate"}' --set csi.nodeUpdateStrategy.type=RollingUpdate --set csi.nodeUpdateStrategy.rollingUpdate.maxSurge=1 --set csi.nodeUpdateStrategy.rollingUpdate.maxUnavailable=0
check_strategy '{"type": "OnDelete"}' --set csi.nodeUpdateStrategy.rollingUpdate.maxUnavailable=2
# the output first: under pipefail a helm that fails (as it should) would fail the grep pipeline too
for bad in Ondelete '""'; do
    refusal=$(helm template daos-operator "$chart" -n daos-system -f "$chart/ci/csi-values.yaml" --set "csi.nodeUpdateStrategy.type=$bad" 2>&1 || true)
    if grep -q 'csi.nodeUpdateStrategy.type must be RollingUpdate or OnDelete' <<<"$refusal"; then
        echo "ok    csi updateStrategy type $bad refused"
    else
        echo "FAIL  csi updateStrategy type $bad was not refused"; fail=1
    fi
done
# clients of the node agent do not register their metrics with it (they could not be read, and
# their shared memory would pile up); an entry's own extraEnv value replaces the default
if grep -q 'clientMetricsEnv' "$chart/templates/hostmounts.yaml"; then
    metricsenv() { helm template daos-operator "$chart" -n daos-system "$@" 2>&1 | python3 -c '
import sys, yaml
out = []
for d in yaml.safe_load_all(sys.stdin):
    if d and d["kind"] in ("DaemonSet", "Deployment"):
        for c in d["spec"]["template"]["spec"]["containers"]:
            env = c.get("env") or []
            if any(e["name"] == "DAOS_AGENT_DRPC_DIR" for e in env) and c["name"] != "daos-csi":
                out.append(",".join(e.get("value", "?") for e in env if e["name"] == "D_CLIENT_METRICS_REGISTER") or "unset")
print(" ".join(out))' 2>&1; }
    check_metricsenv() {   # check_metricsenv <want> <helm args...>
        local want=$1 got; shift
        got=$(metricsenv "$@")
        if [ "$got" = "$want" ]; then echo "ok    D_CLIENT_METRICS_REGISTER: $got"; else echo "FAIL  D_CLIENT_METRICS_REGISTER: $got, want $want"; fail=1; fi
    }
    check_metricsenv "0 0" -f "$chart/ci/hostmounts-values.yaml"
    check_metricsenv "0 1" -f "$chart/ci/hostmounts-values.yaml" \
        --set 'hostMounts[1].extraEnv[0].name=D_CLIENT_METRICS_REGISTER' --set-string 'hostMounts[1].extraEnv[0].value=1'
    n=$(metricsenv -f "$chart/ci/vllm-values.yaml")
    if [ -n "$n" ] && ! grep -qvE '^0( 0)*$' <<<"$n"; then echo "ok    D_CLIENT_METRICS_REGISTER in vLLM: $n"; else echo "FAIL  D_CLIENT_METRICS_REGISTER in vLLM: $n"; fail=1; fi
fi
# csi.mountMode (daos-csi ADR-csi-002): pod passes the mount pod flags and a namespaced Role and
# drops the node plugin's agent sidecar; process (the default) renders none of that; pod without
# the node agent, and a mode that is neither, are refused with their own message.
if grep -q 'mountMode' "$chart/templates/csi.yaml"; then
    mp=$(helm template daos-operator "$chart" -n daos-system -f "$chart/ci/csi-mountpod-values.yaml" 2>&1 | python3 -c 'import sys, yaml
docs = [d for d in yaml.safe_load_all(sys.stdin) if d]
ds = [d for d in docs if d["kind"] == "DaemonSet" and d["metadata"]["name"] == "daos-csi-node"][0]["spec"]["template"]["spec"]
args = " ".join([c for c in ds["containers"] if c["name"] == "daos-csi"][0]["args"])
role = [d for d in docs if d["kind"] == "Role" and d["metadata"]["name"] == "daos-csi-node-mount"]
ok = ("--mount-mode=pod" in args and "--mount-agent-dir=/var/run/daos-operator/agent/daos" in args
      and "--mount-namespace=daos-system" in args and "--mount-image=" in args and not ds.get("initContainers")
      and role and set(role[0]["rules"][0]["verbs"]) >= {"create", "delete", "get", "list"}
      and [c for c in ds["containers"] if c["name"] == "daos-csi"][0]["image"].endswith(":mount-pod"))
print("ok" if ok else "bad: " + args)' 2>&1)
    if [ "$mp" = ok ]; then echo "ok    csi mountMode pod renders mount pod flags and Role"; else echo "FAIL  csi mountMode pod: $mp"; fail=1; fi
    if helm template daos-operator "$chart" -n daos-system -f "$chart/ci/csi-values.yaml" 2>&1 | grep -q -e '--mount-mode' -e 'daos-csi-node-mount'; then
        echo "FAIL  csi mountMode process (default) renders mount pod settings"; fail=1
    else
        echo "ok    csi mountMode process renders no mount pod settings"
    fi
    # the mount pods' agent socket is that of csi.system: this release's clientAgent.hostSocketDir
    # only for its own system; another system's default path, unless mountPod.agentSocketHostPath
    agentdir() { helm template daos-operator "$chart" -n daos-system -f "$chart/ci/csi-mountpod-values.yaml" \
        --set system.spec.clientAgent.hostSocketDir=/run/daos-local "$@" --show-only templates/csi.yaml 2>&1 |
        grep -o -e '--mount-agent-dir=[^"]*' | head -1; }
    for case in "|--mount-agent-dir=/run/daos-local" \
                "--set csi.system=other|--mount-agent-dir=/var/run/daos-operator/agent/other" \
                "--set csi.system=other --set csi.mountPod.agentSocketHostPath=/run/other|--mount-agent-dir=/run/other"; do
        args="${case%%|*}"; want="${case#*|}"; got=$(agentdir $args)
        if [ "$got" = "$want" ]; then echo "ok    csi mount agent dir ${args:-own system}"; else echo "FAIL  csi mount agent dir ${args:-own system}: $got, want $want"; fail=1; fi
    done
    # agent socket volumes: the node agent's host dir at a path of the plugin's own (the host path
    # may be /var/run/daos_agent, the process mode sidecar's mountPath), and the class by default
    # even when the release's values predate csi.agentSocketVolume.storageClass (--reuse-values)
    asv=$(helm template daos-operator "$chart" -n daos-system -f "$chart/ci/csi-values.yaml" --set csi.image.tag=x \
        --set system.spec.clientAgent.enabled=true --set system.spec.clientAgent.hostSocketDir=/var/run/daos_agent \
        --set csi.agentSocketVolume.enabled=true --set csi.agentSocketVolume.storageClass=null --show-only templates/csi.yaml 2>&1 | python3 -c '
import sys, yaml
docs = [d for d in yaml.safe_load_all(sys.stdin) if d]
ds = [d for d in docs if d["kind"] == "DaemonSet"][0]["spec"]["template"]["spec"]
c = [c for c in ds["containers"] if c["name"] == "daos-csi"][0]
paths = [m["mountPath"] for m in c["volumeMounts"]]
na = [m for m in c["volumeMounts"] if m["name"] == "nodeagent"][0]
host = [v for v in ds["volumes"] if v["name"] == "nodeagent"][0]["hostPath"]["path"]
sc = [d for d in docs if d["kind"] == "StorageClass" and d["parameters"].get("type") == "agent-socket"]
ok = (len(paths) == len(set(paths)) and "/var/run/daos_agent" in paths and host == "/var/run/daos_agent"
      and na["readOnly"] and "--agent-socket-dir=" + na["mountPath"] in c["args"]
      and len(sc) == 1 and sc[0]["metadata"]["name"] == "daos-agent")
print("ok" if ok else "bad: %s %s %s" % (paths, c["args"], [x["metadata"]["name"] for x in sc]))' 2>&1)
    if [ "$asv" = ok ]; then echo "ok    csi agentSocketVolume renders its own mount path and the class"; else echo "FAIL  csi agentSocketVolume: $asv"; fail=1; fi
    if helm template daos-operator "$chart" -n daos-system -f "$chart/ci/csi-values.yaml" --set csi.image.tag=x \
        --set system.spec.clientAgent.enabled=true --set csi.agentSocketVolume.enabled=true \
        --set csi.agentSocketVolume.storageClass.create=false --show-only templates/csi.yaml 2>&1 | grep -q 'type: agent-socket'; then
        echo "FAIL  csi agentSocketVolume storageClass.create=false still renders the class"; fail=1
    else
        echo "ok    csi agentSocketVolume storageClass.create=false renders no class"
    fi
    for case in "csi.mountMode=pod --set system.spec.clientAgent.enabled=false --set csi.image.tag=x|enable system.spec.clientAgent" "csi.mountMode=Pod|must be process or pod"; do
        set_="${case%%|*}"; want="${case#*|}"
        refusal=$(helm template daos-operator "$chart" -n daos-system -f "$chart/ci/csi-values.yaml" --set $set_ 2>&1 || true)
        if grep -q "$want" <<<"$refusal"; then echo "ok    csi $set_ refused"; else echo "FAIL  csi $set_ was not refused"; fail=1; fi
    done
    # pod mode with the appVersion default image: refused while that image predates --mount-mode
    # (daos-csi v0.3.0), rendered from then on
    old_chart="$out/chart-appversion-v0.2.0"; rm -rf "$old_chart"; cp -r "$chart" "$old_chart"
    sed -i 's/^appVersion: .*/appVersion: "v0.2.0"/' "$old_chart/Chart.yaml"
    for c in "$old_chart|refused" "$chart|rendered"; do
        dir="${c%%|*}"; want="${c#*|}"; app=$(sed -n 's/^appVersion: "*\([^"]*\)"*/\1/p' "$dir/Chart.yaml")
        res=$(helm template daos-operator "$dir" -n daos-system -f "$chart/ci/csi-values.yaml" \
            --set csi.mountMode=pod --set system.spec.clientAgent.enabled=true 2>&1) && rc=0 || rc=$?
        if [ $rc -ne 0 ] && grep -q "needs a daos-csi image with --mount-mode" <<<"$res"; then got=refused
        elif [ $rc -eq 0 ]; then got=rendered; else got="failed: $(tail -1 <<<"$res")"; fi
        if [ "$got" = "$want" ]; then echo "ok    csi mountMode pod, default image, appVersion $app $want"
        else echo "FAIL  csi mountMode pod, default image, appVersion $app: $got, want $want"; fail=1; fi
    done
    # csi.mountPod.drainWait passes --mount-drain-wait (mount pod stage 2): refused with a default
    # image that predates it, rendered with an image tag or a later appVersion, absent when empty
    for v in 0.3.1 0.3.2; do rm -rf "$out/chart-appversion-v$v"; cp -r "$chart" "$out/chart-appversion-v$v"
        sed -i "s/^appVersion: .*/appVersion: \"v$v\"/" "$out/chart-appversion-v$v/Chart.yaml"; done
    pre_chart="$out/chart-appversion-v0.3.1"; new_chart="$out/chart-appversion-v0.3.2"
    drainwait() { local dir=$1; shift; res=$(helm template daos-operator "$dir" -n daos-system -f "$chart/ci/csi-mountpod-values.yaml" "$@" 2>&1) && rc=0 || rc=$?
        if [ $rc -ne 0 ] && grep -q "needs a daos-csi image with --mount-drain-wait" <<<"$res"; then echo refused
        elif [ $rc -ne 0 ]; then echo "failed: $(tail -1 <<<"$res")"
        else grep -o -e '--mount-drain-wait=[^"]*' <<<"$res" | head -1 || true; fi; }
    for case in "$pre_chart --set csi.image.tag= --set csi.mountPod.drainWait=2m|refused" \
                "$new_chart --set csi.image.tag= --set csi.mountPod.drainWait=2m|--mount-drain-wait=2m" \
                "$pre_chart --set csi.mountPod.drainWait=2m|--mount-drain-wait=2m" \
                "$pre_chart --set csi.image.tag= --set csi.mountPod.drainWait=|"; do
        args="${case%%|*}"; want="${case#*|}"; got=$(drainwait $args)
        if [ "$got" = "$want" ]; then echo "ok    csi drainWait ${args#$out/} -> ${want:-no flag}"
        else echo "FAIL  csi drainWait ${args#$out/}: '$got', want '${want:-no flag}'"; fail=1; fi
    done
    # csi.mountPod.safeToEvict=false passes --mount-safe-to-evict=false (the driver default is true):
    # refused when the image's tag (default or an explicit whole SemVer) predates the flag, trusted
    # for any other tag (no version, or one semverCompare cannot read), nothing passed for true, and the node
    # plugin may patch pods (it fixes the annotation on mount pods it adopts)
    rm -rf "$out/chart-appversion-v0.3.3"; cp -r "$chart" "$out/chart-appversion-v0.3.3"
    sed -i 's/^appVersion: .*/appVersion: "v0.3.3"/' "$out/chart-appversion-v0.3.3/Chart.yaml"
    old_chart="$out/chart-appversion-v0.3.2"; ste_chart="$out/chart-appversion-v0.3.3"
    safeevict() { local dir=$1; shift; res=$(helm template daos-operator "$dir" -n daos-system -f "$chart/ci/csi-mountpod-values.yaml" "$@" 2>&1) && rc=0 || rc=$?
        if [ $rc -ne 0 ] && grep -q "needs a daos-csi image with --mount-safe-to-evict" <<<"$res"; then echo refused
        elif [ $rc -ne 0 ]; then echo "failed: $(tail -1 <<<"$res")"
        else grep -o -e '--mount-safe-to-evict=[^"]*' <<<"$res" | head -1 || true; fi; }
    for case in "$old_chart --set csi.image.tag= --set csi.mountPod.safeToEvict=false|refused" \
                "$ste_chart --set csi.image.tag= --set csi.mountPod.safeToEvict=false|--mount-safe-to-evict=false" \
                "$old_chart --set csi.mountPod.safeToEvict=false|--mount-safe-to-evict=false" \
                "$old_chart --set csi.image.tag=|" \
                "$ste_chart --set csi.image.tag= --set csi.mountPod.safeToEvict=true|" \
                "$ste_chart --set csi.image.tag=v0.3.2 --set csi.mountPod.safeToEvict=false|refused" \
                "$old_chart --set csi.image.tag=v0.3.3 --set csi.mountPod.safeToEvict=false|--mount-safe-to-evict=false" \
                "$ste_chart --set csi.image.tag=v0.3.2-rc.1 --set csi.mountPod.safeToEvict=false|refused" \
                "$old_chart --set csi.image.tag=v0.3.3_hotfix --set csi.mountPod.safeToEvict=false|--mount-safe-to-evict=false" \
                "$old_chart --set csi.image.tag=stage2-2d32cb6 --set csi.mountPod.safeToEvict=false|--mount-safe-to-evict=false"; do
        args="${case%%|*}"; want="${case#*|}"; got=$(safeevict $args)
        if [ "$got" = "$want" ]; then echo "ok    csi safeToEvict ${args#$out/} -> ${want:-no flag}"
        else echo "FAIL  csi safeToEvict ${args#$out/}: '$got', want '${want:-no flag}'"; fail=1; fi
    done
    # csi.maxVolumesPerNode passes --max-volumes-per-node (daos-csi v0.3.4+, ADR-csi-002 open
    # question 5): refused when the image's whole-SemVer tag predates it, trusted otherwise, nothing
    # passed for 0, a negative value refused
    maxvols() { local dir=$1; shift; res=$(helm template daos-operator "$dir" -n daos-system -f "$chart/ci/csi-mountpod-values.yaml" "$@" 2>&1) && rc=0 || rc=$?
        if [ $rc -ne 0 ] && grep -q "needs a daos-csi image with --max-volumes-per-node" <<<"$res"; then echo refused
        elif [ $rc -ne 0 ] && grep -q "maxVolumesPerNode must not be negative" <<<"$res"; then echo negative
        elif [ $rc -ne 0 ]; then echo "failed: $(tail -1 <<<"$res")"
        else grep -o -e '--max-volumes-per-node=[^"]*' <<<"$res" | head -1 || true; fi; }
    for case in "$ste_chart --set csi.image.tag= --set csi.maxVolumesPerNode=40|refused" \
                "$ste_chart --set csi.image.tag=v0.3.4 --set csi.maxVolumesPerNode=40|--max-volumes-per-node=40" \
                "$ste_chart --set csi.image.tag=open46-8a5903d --set csi.maxVolumesPerNode=40|--max-volumes-per-node=40" \
                "$ste_chart --set csi.image.tag= --set csi.maxVolumesPerNode=0|" \
                "$ste_chart --set csi.maxVolumesPerNode=-1|negative"; do
        args="${case%%|*}"; want="${case#*|}"; got=$(maxvols $args)
        if [ "$got" = "$want" ]; then echo "ok    csi maxVolumesPerNode ${args#$out/} -> ${want:-no flag}"
        else echo "FAIL  csi maxVolumesPerNode ${args#$out/}: '$got', want '${want:-no flag}'"; fail=1; fi
    done
    # csi.mountPod.hungRestart passes --mount-hung-restart (after daos-csi v0.3.6): refused when
    # the image's whole-SemVer tag predates it, trusted otherwise, nothing passed when empty
    hungrestart() { local dir=$1; shift; res=$(helm template daos-operator "$dir" -n daos-system -f "$chart/ci/csi-mountpod-values.yaml" "$@" 2>&1) && rc=0 || rc=$?
        if [ $rc -ne 0 ] && grep -q "needs a daos-csi image with --mount-hung-restart" <<<"$res"; then echo refused
        elif [ $rc -ne 0 ] && grep -q "values don't meet the specifications of the schema" <<<"$res"; then echo schema
        elif [ $rc -ne 0 ]; then echo "failed: $(tail -1 <<<"$res")"
        else grep -o -e '--mount-hung-restart=[^"]*' <<<"$res" | head -1 || true; fi; }
    for case in "$ste_chart --set csi.image.tag= --set csi.mountPod.hungRestart=2m|refused" \
                "$ste_chart --set csi.image.tag=v0.3.6 --set csi.mountPod.hungRestart=2m|refused" \
                "$ste_chart --set csi.image.tag=v0.3.7 --set csi.mountPod.hungRestart=2m|--mount-hung-restart=2m" \
                "$ste_chart --set csi.image.tag=v0.3.6_hotfix --set csi.mountPod.hungRestart=0s|--mount-hung-restart=0s" \
                "$ste_chart --set csi.image.tag=v0.3.6 --set csi.mountPod.hungRestart=0s|refused" \
                "$ste_chart --set csi.image.tag=v0.3.7 --set csi.mountPod.hungRestart=0|--mount-hung-restart=0" \
                "$ste_chart --set csi.image.tag=v0.3.7 --set csi.mountPod.hungRestart=5|schema" \
                "$ste_chart --set csi.image.tag=stattimeout-d3d85c8 --set csi.mountPod.hungRestart=2m|--mount-hung-restart=2m" \
                "$ste_chart --set csi.image.tag=v0.3.7|"; do
        args="${case%%|*}"; want="${case#*|}"; got=$(hungrestart $args)
        if [ "$got" = "$want" ]; then echo "ok    csi hungRestart ${args#$out/} -> ${want:-no flag}"
        else echo "FAIL  csi hungRestart ${args#$out/}: '$got', want '${want:-no flag}'"; fail=1; fi
    done
    # csi TLS: the node plugin's agent sidecar (agent set) and its daos-csi container (admin set)
    # get <system>-certs whenever this release's own system runs with TLS (allowInsecure false),
    # whatever csi.tls says; for a system made elsewhere (csi.system) only csi.tls turns them on.
    # The controller only writes DaosContainer resources and never talks to DAOS: no certificates.
    # Prints "<node mounts>/<node volumes> controller=<mounts+volumes>".
    certs() { helm template daos-operator "$chart" -n daos-system -f "$chart/ci/csi-values.yaml" "$@" 2>&1 | python3 -c '
import sys, yaml
node = ctrl = "?"
for d in yaml.safe_load_all(sys.stdin):
    if not d or d.get("kind") not in ("DaemonSet", "Deployment"):
        continue
    s = d["spec"]["template"]["spec"]
    vols = sorted(v["name"] for v in s.get("volumes", []) if v["name"].startswith("certs-") and v.get("secret"))
    mounts = sorted(c["name"] + ":" + m["name"] for c in s.get("initContainers", []) + s["containers"]
                    for m in c.get("volumeMounts", []) if m["name"].startswith("certs-"))
    if d["metadata"]["name"] == "daos-csi-node":
        node = "%s/%s" % (",".join(mounts) or "-", ",".join(vols) or "-")
    elif d["metadata"]["name"] == "daos-csi-controller":
        ctrl = str(len(mounts) + len(vols))
print("%s controller=%s" % (node, ctrl))'; }
    on="agent:certs-agent,daos-csi:certs-admin/certs-admin,certs-agent controller=0"
    off="-/- controller=0"
    for case in "--set system.spec.allowInsecure=true|$off" \
                "--set system.spec.allowInsecure=false|$on" \
                "--set system.spec.allowInsecure=false --set csi.tls=false|$on" \
                "--set system.spec.allowInsecure=true --set csi.tls=true|$on" \
                "--set system.spec.allowInsecure=false --set csi.system=other|$off" \
                "--set system.spec.allowInsecure=false --set csi.system=other --set csi.tls=true|$on"; do
        args="${case%%|*}"; want="${case#*|}"; got=$(certs $args)
        if [ "$got" = "$want" ]; then echo "ok    csi certs $args -> $want"
        else echo "FAIL  csi certs $args: $got, want $want"; fail=1; fi
    done
    # daos-csi is the first container of both CSI workloads: the kubelet pulls and starts them in
    # order and every sidecar gives up on csi.sock after 30 s, so behind a slow first pull of the
    # daos-csi image (an upgrade) each one restarted once
    for mode in "process" "pod --set system.spec.clientAgent.enabled=true"; do
        got=$(helm template daos-operator "$chart" -n daos-system -f "$chart/ci/csi-values.yaml" --set csi.mountMode=$mode | python3 -c '
import sys, yaml
print(" ".join(sorted("%s=%s" % (d["metadata"]["name"], d["spec"]["template"]["spec"]["containers"][0]["name"])
               for d in yaml.safe_load_all(sys.stdin)
               if d and d.get("kind") in ("DaemonSet", "Deployment") and d["metadata"]["name"].startswith("daos-csi-"))))')
        want="daos-csi-controller=daos-csi daos-csi-node=daos-csi"
        if [ "$got" = "$want" ]; then echo "ok    csi container order (${mode%% *}): daos-csi first"
        else echo "FAIL  csi container order (${mode%% *}): $got, want $want"; fail=1; fi
    done
    # the fabric address pin: this release's own system's spec.client.fabricSubnet (with its provider
    # and domain) reaches the node plugin, csi.fabric* overrides or serves a system made elsewhere, a
    # daos-csi whose whole-SemVer tag predates --fabric-subnet is refused, nothing without a subnet
    fabric() { res=$(helm template daos-operator "$chart" -n daos-system -f "$chart/ci/csi-values.yaml" "$@" 2>&1) && rc=0 || rc=$?
        if [ $rc -ne 0 ] && grep -q "needs a daos-csi image with --fabric-subnet" <<<"$res"; then echo refused
        elif [ $rc -ne 0 ] && grep -q "the fabric subnet needs the system's provider" <<<"$res"; then echo noprovider
        elif [ $rc -ne 0 ]; then echo "failed: $(tail -1 <<<"$res")"
        else { grep -o -e '--fabric-[a-z]*=[^"]*' <<<"$res" || true; } | tr '\n' ' ' | sed 's/ $//'; fi; }
    for case in "--set csi.image.tag=v0.3.5|" \
                "--set csi.image.tag=v0.3.5 --set system.spec.client.fabricSubnet=172.22.94.0/24|--fabric-subnet=172.22.94.0/24 --fabric-provider=ofi+tcp" \
                "--set csi.image.tag=v0.3.5 --set system.spec.client.fabricSubnet=172.22.94.0/24 --set system.spec.client.fabricDomain=mlx5_0|--fabric-subnet=172.22.94.0/24 --fabric-provider=ofi+tcp --fabric-domain=mlx5_0" \
                "--set csi.image.tag=v0.3.5 --set system.spec.client.fabricSubnet=172.22.94.0/24 --set csi.fabricSubnet=10.10.35.0/24|--fabric-subnet=10.10.35.0/24 --fabric-provider=ofi+tcp" \
                "--set csi.image.tag=v0.3.5 --set csi.system=other --set system.spec.client.fabricSubnet=172.22.94.0/24|" \
                "--set csi.image.tag=v0.3.5 --set csi.system=other --set csi.fabricSubnet=10.10.35.0/24 --set csi.fabricProvider=ofi+verbs;ofi_rxm|--fabric-subnet=10.10.35.0/24 --fabric-provider=ofi+verbs;ofi_rxm" \
                "--set csi.image.tag=v0.3.5 --set csi.system=other --set csi.fabricSubnet=10.10.35.0/24|noprovider" \
                "--set csi.image.tag=v0.3.5 --set csi.system=other --set csi.fabricSubnet=10.10.35.0/24 --set csi.fabricDomain=mlx5_0|--fabric-subnet=10.10.35.0/24 --fabric-domain=mlx5_0" \
                "--set csi.image.tag=v0.3.5 --set system.spec.provider=null --set system.spec.client.fabricSubnet=172.22.94.0/24|--fabric-subnet=172.22.94.0/24 --fabric-provider=ofi+verbs;ofi_rxm" \
                "--set csi.image.tag=v0.3.4 --set system.spec.client.fabricSubnet=172.22.94.0/24|refused" \
                "--set csi.image.tag=fab-067bcc4 --set system.spec.client.fabricSubnet=172.22.94.0/24|--fabric-subnet=172.22.94.0/24 --fabric-provider=ofi+tcp"; do
        args="${case%%|*}"; want="${case#*|}"; got=$(fabric $args)
        if [ "$got" = "$want" ]; then echo "ok    csi fabric $args -> ${want:-no flag}"
        else echo "FAIL  csi fabric $args: '$got', want '${want:-no flag}'"; fail=1; fi
    done
    # criticalPodQuota (ADR-csi-002 open question 4): a PriorityClass-scoped quota in the release
    # namespace by default, none when off
    q=$(helm template daos-operator "$chart" -n daos-system -f "$chart/ci/csi-mountpod-values.yaml" | grep -c -e '^kind: ResourceQuota' -e 'scopeName: PriorityClass' || true)
    q0=$(helm template daos-operator "$chart" -n daos-system -f "$chart/ci/csi-mountpod-values.yaml" --set criticalPodQuota.enabled=false | grep -c '^kind: ResourceQuota' || true)
    if [ "$q" = 2 ] && [ "$q0" = 0 ]; then echo "ok    criticalPodQuota on by default, off when disabled"
    else echo "FAIL  criticalPodQuota: on=$q (want 2 lines) off=$q0 (want 0)"; fail=1; fi
    # mount propagation webhook (open question 6): its own entry in the shared configuration, the
    # webhook server without interception, refused without csi
    mp=$(helm template daos-operator "$chart" -n daos-system -f "$chart/ci/csi-mountpod-values.yaml" --set interception.enabled=false)
    if grep -q 'path: /mutate-daos-mount-propagation' <<<"$mp" && grep -q -e '- --mount-propagation$' <<<"$mp" \
        && ! grep -q 'name: interception.daos.gluesys.com' <<<"$mp" && grep -q 'containerPort: 9443' <<<"$mp"; then
        echo "ok    mountPropagationWebhook alone: its entry, the flag and the webhook port"
    else echo "FAIL  mountPropagationWebhook alone did not render its entry, flag and port"; fail=1; fi
    # an upgrade with --reuse-values keeps old values without these maps: still renders, quota on,
    # no mount propagation webhook, interception as configured
    # (interception null: a release from before the interception map, e.g. an internal 0.2.1 build)
    for icp in false true null; do
        if [ $icp = null ]; then ic=(--set interception=null); else ic=(--set interception.enabled=$icp); fi
        res=$(helm template daos-operator "$chart" -n daos-system -f "$chart/ci/csi-mountpod-values.yaml" \
            --set csi.mountPropagationWebhook=null --set criticalPodQuota=null "${ic[@]}" 2>&1) && rc=0 || rc=$?
        wh=$(grep -c -e 'name: interception.daos.gluesys.com' -e 'name: mount-propagation.daos.gluesys.com' <<<"$res" || true)
        want_wh=0; [ $icp = true ] && want_wh=1
        if [ $rc -eq 0 ] && [ "$wh" = "$want_wh" ] && ! grep -q -e '- --mount-propagation$' <<<"$res" \
            && grep -q 'pods: "1000000"' <<<"$res" && grep -q 'system-cluster-critical' <<<"$res"; then
            echo "ok    values without the new maps (interception $icp): quota on, webhooks $want_wh"
        else echo "FAIL  values without the new maps (interception $icp): rc=$rc webhooks=$wh: $(tail -1 <<<"$res")"; fail=1; fi
    done
    refusal=$(helm template daos-operator "$chart" -n daos-system --set csi.mountPropagationWebhook.enabled=true 2>&1 || true)
    if grep -q "mountPropagationWebhook.enabled needs csi.enabled" <<<"$refusal"; then
        echo "ok    mountPropagationWebhook without csi refused"
    else echo "FAIL  mountPropagationWebhook without csi was not refused"; fail=1; fi
    # the pods rule of the node plugin's mount Role (documents split on ---)
    if helm template daos-operator "$chart" -n daos-system -f "$chart/ci/csi-mountpod-values.yaml" \
        | awk '/^---/{r=0} /^kind: Role$/{k=1} /^  name: daos-csi-node-mount$/{if(k)r=1} /^kind:/{if($2!="Role")k=0} r' \
        | grep -A2 'resources: \[pods\]' | grep -q 'verbs: \[.*patch'; then
        echo "ok    csi node mount Role may patch pods"
    else echo "FAIL  csi node mount Role lacks patch on pods"; fail=1; fi
fi
# A tag that YAML/--set reads as a number (all-digit commit hash) must be refused, not rendered
# as "%!s(float64=...)" (daos-operator MR !8, 2026-10-03). Only once the chart has the guard.
if grep -q 'daos-operator.tag' "$chart/templates/_helpers.tpl"; then
    if helm template daos-operator "$chart" -n daos-system --set image.tag=17519342 >/dev/null 2>&1; then
        echo "FAIL  numeric image.tag was accepted"; fail=1
    else
        echo "ok    numeric image.tag refused"
    fi
fi
# A StorageClass for a pool in a DaosSystem daos-csi does not serve must be refused (MR !79 review).
# The pool is complete (name, size, storageClass) and the error text is checked, so a render that
# fails for some other reason does not count as the refusal.
if [ -f "$chart/templates/pools.yaml" ] && grep -q 'csiSys' "$chart/templates/pools.yaml"; then
    other="$out/pools-other-system.yaml"
    printf '%s\n' 'pools:' '  - {name: elsewhere, size: 1Ti, systemRef: other, storageClass: {}}' > "$other"
    if helm template daos-operator "$chart" -n daos-system -f "$chart/ci/pools-values.yaml" -f "$other" \
          > "$out/pools-other-system.txt" 2>&1; then
        echo "FAIL  pools[] StorageClass for another DaosSystem was accepted"; fail=1
    elif grep -q 'daos-csi serves' "$out/pools-other-system.txt"; then
        echo "ok    pools[] StorageClass for another DaosSystem refused"
    else
        echo "FAIL  pools[] other-system render failed for another reason:"; sed 's/^/    /' "$out/pools-other-system.txt" | head -5; fail=1
    fi
fi
# lmcacheMode: mp cannot carry the rank guard (in-process only) nor run on rbln; both must be refused
# with their own message, not render a pod that never attaches its connector.
if grep -q 'lmcacheMode' "$chart/templates/vllm.yaml"; then
    for case in "rankGuard: {enabled: true}|rankGuard is in-process only" "accelerator: rbln|not available with accelerator rbln"; do
        extra="${case%%|*}"; want="${case#*|}"
        bad="$out/vllm-mp-bad.yaml"
        printf '%s\n' 'vllm:' '  services:' '    - name: bad' '      image: x' '      lmcacheMode: mp' \
            '      poolRef: p' '      containerRef: c' '      model: {path: /m}' "      $extra" > "$bad"
        if helm template daos-operator "$chart" -n daos-system -f "$bad" > "$out/vllm-mp-bad.txt" 2>&1; then
            echo "FAIL  lmcacheMode mp with '$extra' was accepted"; fail=1
        elif grep -q "$want" "$out/vllm-mp-bad.txt"; then
            echo "ok    lmcacheMode mp with '$extra' refused"
        else
            echo "FAIL  lmcacheMode mp with '$extra' failed for another reason:"; sed 's/^/    /' "$out/vllm-mp-bad.txt" | head -5; fail=1
        fi
    done
fi
# The mp launcher itself (rendered bash): run it with a stub python3.12 that plays the MP server
# and vLLM. A port someone else already listens on must fail the pod without starting vLLM (the
# node's port under hostNetwork; !94 review); the normal path must hand vLLM the chart's args.
if grep -q 'lmcacheMode' "$chart/templates/vllm.yaml"; then
    t="$out/mp-launcher"; rm -rf "$t"; mkdir -p "$t/bin"
    port=$((20000 + RANDOM % 20000))
    printf '%s\n' 'vllm:' '  services:' '    - {name: l, image: x, lmcacheMode: mp, poolRef: p, containerRef: c, model: {path: /m},' \
        "       port: 8100, mp: {port: $port, startTimeoutSeconds: 20}}" > "$t/values.yaml"
    helm template daos-operator "$chart" -n daos-system -f "$t/values.yaml" --show-only templates/vllm.yaml \
        | python3 -c 'import sys,yaml
for d in yaml.safe_load_all(sys.stdin):
    if d and d["kind"] == "Deployment":
        c = d["spec"]["template"]["spec"]["containers"][0]
        open(sys.argv[1], "w").write(c["command"][2]); open(sys.argv[2], "w").write("\n".join(c["args"]) + "\n")' "$t/launch.sh" "$t/args"
    cat > "$t/bin/python3.12" <<STUB
#!/bin/bash
case "\$2" in
  lmcache_daos.mp.server) exec python3 -c 'import socket,time; s=socket.socket(); s.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1); s.bind(("127.0.0.1", $port)); s.listen(); time.sleep(20)' ;;
  vllm.entrypoints.openai.api_server) shift 2; printf '%s\n' "\$@" > "$t/vllm-called"; exit 0 ;;
esac
STUB
    chmod +x "$t/bin/python3.12"
    # 1) occupied port: refused, vLLM never runs
    python3 -c "import socket,time; s=socket.socket(); s.bind(('127.0.0.1', $port)); s.listen(); time.sleep(15)" & occ=$!; sleep 1
    rm -f "$t/vllm-called"
    if PATH="$t/bin:$PATH" bash -c "$(cat "$t/launch.sh")" vllm $(cat "$t/args") > "$t/occupied.log" 2>&1; then
        echo "FAIL  mp launcher started with port $port already taken"; fail=1
    elif [ -e "$t/vllm-called" ]; then
        echo "FAIL  mp launcher ran vLLM against someone else's server"; fail=1
    else
        echo "ok    mp launcher refuses an occupied port"
    fi
    kill $occ 2>/dev/null || true; wait $occ 2>/dev/null || true; sleep 1
    # 2) normal: our server comes up, vLLM gets the chart's args unchanged
    rm -f "$t/vllm-called"
    if PATH="$t/bin:$PATH" bash -c "$(cat "$t/launch.sh")" vllm $(cat "$t/args") > "$t/normal.log" 2>&1 \
          && cmp -s "$t/args" "$t/vllm-called"; then
        echo "ok    mp launcher starts vLLM with the chart's args"
    else
        echo "FAIL  mp launcher normal path:"; sed 's/^/    /' "$t/normal.log" | head -5; fail=1
    fi
    pkill -f "s.bind((\"127.0.0.1\", $port))" 2>/dev/null || true
fi
# hostMounts: values that would give a mount nobody can use, or two entries fighting over a
# path, are refused with their own message; and the launch script detaches a stale mount before
# it mounts, waits for the agent socket, and hands dfuse the chart's flags unchanged.
if [ -f "$chart/templates/hostmounts.yaml" ]; then
    hm() { helm template daos-operator "$chart" -n daos-system -f "$chart/ci/hostmounts-values.yaml" "$@"; }
    for case in \
        "hostMounts[0].hostPath=/vfroot|sits directly under /" \
        "hostMounts[0].hostPath=rel/x|must be absolute" \
        "hostMounts[1].hostPath=/vfroot/daos/sub|overlaps" \
        "hostMounts[1].name=vfroot|is used twice" \
        "hostMounts[0].pool=a b|is not a DAOS label or UUID" \
        "hostMounts[0].updateStrategy.type=Recreate|must be OnDelete or RollingUpdate" \
        "hostMounts[0].updateStrategy.type=RollingUpdate,hostMounts[0].updateStrategy.rollingUpdate.maxSurge=1,hostMounts[0].updateStrategy.rollingUpdate.maxUnavailable=0|hostMounts\[vfroot\].*maxSurge must be 0" \
        "hostMounts[0].updateStrategy.type=RollingUpdate,hostMounts[0].updateStrategy.rollingUpdate.maxSurge=25%|hostMounts\[vfroot\].*maxSurge must be 0" \
        "system.spec.clientAgent.enabled=false|dfuse uses the node agent"; do
        set_="${case%%|*}"; want="${case#*|}"
        if hm --set "$set_" > "$out/hostmounts-bad.txt" 2>&1; then
            echo "FAIL  hostMounts $set_ was accepted"; fail=1
        elif grep -q "$want" "$out/hostmounts-bad.txt"; then
            echo "ok    hostMounts $set_ refused"
        else
            echo "FAIL  hostMounts $set_ failed for another reason:"; sed 's/^/    /' "$out/hostmounts-bad.txt" | head -5; fail=1
        fi
    done
    # a DaemonSet that rolls by itself cuts every consumer of the mount: the default must stay OnDelete
    if hm --set system.create=true | python3 -c '
import sys, yaml
ds = [d for d in yaml.safe_load_all(sys.stdin) if d and d["kind"] == "DaemonSet" and d["metadata"]["name"].endswith("hostmount-vfroot")]
c = ds[0]["spec"]["template"]["spec"]["containers"][0]
assert ds[0]["spec"]["updateStrategy"] == {"type": "OnDelete"}, ds[0]["spec"]["updateStrategy"]
for probe in ("livenessProbe", "readinessProbe"):  # a stat on the mount hangs uninterruptibly while the servers are away
    assert "stat " not in " ".join(c[probe]["exec"]["command"]), probe + " must not touch the file system"
prop = [m for m in c["volumeMounts"] if m["name"] == "parent"][0]
assert prop["mountPropagation"] == "Bidirectional"'; then
        echo "ok    hostMounts defaults: OnDelete, probes off the file system, Bidirectional"
    else
        echo "FAIL  hostMounts defaults"; fail=1
    fi
    t="$out/hostmount-launcher"; rm -rf "$t"; mkdir -p "$t/bin" "$t/mnt"
    # the socket gets a short path of its own: sun_path holds 107 bytes and $out can be deep
    ad=$(mktemp -d)
    hm | python3 -c '
import sys, yaml
t = sys.argv[1]
ds = [d for d in yaml.safe_load_all(sys.stdin) if d and d["kind"] == "DaemonSet" and d["metadata"]["name"].endswith("hostmount-vfroot")]
cmd = ds[0]["spec"]["template"]["spec"]["containers"][0]["command"]
open(t + "/launch.sh", "w").write(cmd[2].replace("/run/hostmount-", t + "/run-")); open(t + "/args", "w").write("\n".join(cmd[4:]) + "\n")' "$t"
    # findmnt: reports the target while $t/stale holds a count above 0; umount lowers it
    printf '%s\n' '#!/bin/sh' "n=\$(cat $t/stale); [ \"\$n\" -gt 0 ] && echo $t/mnt/daos; exit 0" > "$t/bin/findmnt"
    printf '%s\n' '#!/bin/sh' "n=\$(cat $t/stale); echo \$((n-1)) > $t/stale; echo \"\$@\" >> $t/umount-called" > "$t/bin/umount"
    printf '%s\n' '#!/bin/sh' "echo \"\$@\" >> $t/daos-called" > "$t/bin/daos"
    printf '%s\n' '#!/bin/sh' "[ -S $ad/daos_agent.sock ] || { echo no-socket >> $t/dfuse-called; exit 1; }" \
        "printf '%s\n' \"\$@\" >> $t/dfuse-called; echo \$\$ > $t/dfuse-pid; exec sleep 300" > "$t/bin/dfuse"
    chmod +x "$t/bin/"*
    launch() { PATH="$t/bin:$PATH" MOUNT_TARGET="$t/mnt/daos" HOST_PATH=/vfroot/daos POOL=bai CONT=vfroot SYS_NAME=daos_k8s \
        AGENT_DIR=/x DAOS_AGENT_DRPC_DIR="$ad" timeout 60 bash -c "echo \$\$ > $t/pid; $(cat "$t/launch.sh")" dfuse $(cat "$t/args"); }
    # 1) two stale mounts, the agent socket shows up late: detach, wait, mount; TERM stops it cleanly
    #    (its own dfuse is gone: checked by pid, as other work on the host may run a sleep 300 too)
    echo 2 > "$t/stale"
    ( sleep 3; python3 -c "import socket,sys; socket.socket(socket.AF_UNIX).bind(sys.argv[1])" "$ad/daos_agent.sock" ) &
    launch > "$t/launch.log" 2>&1 & lp=$!
    # the stub writes its pid after its arguments, just before it becomes the sleep
    for _ in $(seq 40); do [ -s "$t/dfuse-pid" ] && break; sleep 0.5; done
    dp=$(cat "$t/dfuse-pid" 2>/dev/null || true); alive=no
    case "$dp" in ''|*[!0-9]*) dp= ;; *) kill -0 "$dp" 2>/dev/null && alive=yes ;; esac
    kill -TERM "$(cat "$t/pid")"
    if wait $lp && [ "$(wc -l < "$t/umount-called")" = 2 ] && [ -d "$t/mnt/daos" ] \
          && grep -qx -- '--sys-name=daos_k8s bai vfroot' <(sed 's/^container query //' "$t/daos-called") \
          && { echo --foreground; cat "$t/args"; echo "$t/mnt/daos"; } | cmp -s - "$t/dfuse-called" \
          && [ -n "$dp" ] && [ $alive = yes ] && ! kill -0 "$dp" 2>/dev/null; then
        echo "ok    hostMounts launcher: stale mounts detached, waited for the agent, dfuse got the chart's flags, TERM stops it"
    else
        echo "FAIL  hostMounts launcher: (dfuse pid '$dp', alive before TERM: $alive)"; sed 's/^/    /' "$t/launch.log" | head -8; head -8 "$t/dfuse-called" 2>/dev/null; fail=1
    fi
    # 2) a dfuse that keeps exiting must fail the pod after five tries, not spin for ever
    printf '%s\n' '#!/bin/sh' "echo x >> $t/dfuse-tries; exit 1" > "$t/bin/dfuse"; rm -f "$t/dfuse-tries"
    if launch > "$t/launch3.log" 2>&1; then
        echo "FAIL  hostMounts launcher: exit 0 although dfuse never stayed up"; fail=1
    elif [ "$(wc -l < "$t/dfuse-tries")" = 5 ]; then
        echo "ok    hostMounts launcher gives up after 5 quick dfuse exits"
    else
        echo "FAIL  hostMounts launcher: $(wc -l < "$t/dfuse-tries") tries"; sed 's/^/    /' "$t/launch3.log" | tail -5; fail=1
    fi
    # 3) a mount that cannot be detached must stop the pod, not mount on top of it
    printf '%s\n' '#!/bin/sh' 'exit 1' > "$t/bin/umount"; echo 1 > "$t/stale"; rm -f "$t/dfuse-tries"
    if launch > "$t/launch2.log" 2>&1 || [ -e "$t/dfuse-tries" ]; then
        echo "FAIL  hostMounts launcher went on over a stale mount"; fail=1
    else
        echo "ok    hostMounts launcher stops when the stale mount cannot be detached"
    fi
    rm -rf "$ad"
fi
# deploy/host-client/fetch-config.sh (MR !137 review): the output directory is replaced as a whole
# and only by a complete set. Twice in a row into the same path must work as an ordinary user
# (the key of the first run is 0400), and a run whose Secret read fails must leave the previous
# config, CA, certificate and key exactly as they were.
if [ -x "$repo/deploy/host-client/fetch-config.sh" ]; then
    t="$out/fetch-config"; rm -rf "$t"; mkdir -p "$t"
    cat > "$t/kubectl" <<'STUB'
#!/bin/sh
# stub: prints generation $GEN of what is asked for; fails on the key named in $FAIL_ON
case "$*" in
  *configmap*) printf 'name: daos\ntransport_config:\n  allow_insecure: false\n# gen %s\n' "$GEN";;
  *secret*) key=$(echo "$*" | sed 's/.*data \\\{0,1\}"\([^"\\]*\).*/\1/')
            [ "$key" = "${FAIL_ON:-}" ] && { echo "Error from server" >&2; exit 1; }
            echo "$key gen $GEN";;
esac
STUB
    chmod +x "$t/kubectl"
    fc() { KUBECTL="$t/kubectl" "$repo/deploy/host-client/fetch-config.sh" daos daos-system "$t/out"; }
    sum() { (cd "$t/out" && cat daos_agent.yml certs/daosCA.crt certs/agent.crt certs/agent.key 2>&1 | cksum); }
    if GEN=1 fc > "$t/1.log" 2>&1 && GEN=2 fc > "$t/2.log" 2>&1 \
          && [ "$(cat "$t/out/certs/agent.key")" = "agent.key gen 2" ] && grep -q 'gen 2' "$t/out/daos_agent.yml" \
          && [ "$(stat -c %a "$t/out/certs/agent.key")" = 400 ] && [ "$(stat -c %a "$t/out/certs")" = 700 ]; then
        echo "ok    fetch-config twice into the same directory: complete second set, key 0400"
    else
        echo "FAIL  fetch-config twice:"; cat "$t/1.log" "$t/2.log" | sed 's/^/    /' | head -8; fail=1
    fi
    before=$(sum)
    # a file of someone else's in the output directory would be deleted by a successful run:
    # refused before anything changes
    mkdir "$t/out/dfuse"; echo "POOL=bai" > "$t/out/dfuse/vfroot.conf"
    if GEN=9 fc > "$t/9.log" 2>&1; then
        echo "FAIL  fetch-config: ran over a directory holding other files"; fail=1
    elif [ "$(cat "$t/out/dfuse/vfroot.conf")" = "POOL=bai" ] && [ "$(sum)" = "$before" ] \
          && grep -q 'dfuse/vfroot.conf' "$t/9.log" && [ -z "$(ls -d "$t"/out.* 2>/dev/null)" ]; then
        echo "ok    fetch-config refuses an output directory holding other files, and changes nothing"
    else
        echo "FAIL  fetch-config: other files in the output directory"; sed 's/^/    /' "$t/9.log" | head -5; fail=1
    fi
    rm -rf "$t/out/dfuse"
    # the same for an entry with one of our names but of another kind
    mkdir "$t/odd"; echo "name: x" > "$t/odd/daos_agent.yml"; echo keep > "$t/odd/certs"
    if KUBECTL="$t/kubectl" GEN=9 "$repo/deploy/host-client/fetch-config.sh" daos daos-system "$t/odd" > "$t/10.log" 2>&1; then
        echo "FAIL  fetch-config: ran over a directory where certs is a file"; fail=1
    elif [ "$(cat "$t/odd/certs")" = keep ] && [ "$(cat "$t/odd/daos_agent.yml")" = "name: x" ] && grep -q '\./certs' "$t/10.log"; then
        echo "ok    fetch-config refuses an entry with one of its names but of another kind"
    else
        echo "FAIL  fetch-config: certs as a file"; sed 's/^/    /' "$t/10.log" | head -5; fail=1
    fi
    for failon in agent.crt agent.key; do
        if GEN=3 FAIL_ON=$failon fc > "$t/3.log" 2>&1; then
            echo "FAIL  fetch-config: exit 0 although the Secret read of $failon failed"; fail=1
        elif [ "$(sum)" = "$before" ] && [ -z "$(ls -d "$t"/out.* 2>/dev/null)" ]; then
            echo "ok    fetch-config: a failed read of $failon leaves the previous set untouched"
        else
            echo "FAIL  fetch-config: previous set changed after a failed read of $failon"; ls -la "$t" "$t/out" | sed 's/^/    /' | head -12; fail=1
        fi
    done
    # everything fetched, but the new set cannot be put in place: the previous one must come back.
    # mv stub: fails when it is asked to move a directory whose name matches $MV_FAIL
    mkdir -p "$t/bin"; realmv=$(command -v mv)
    printf '%s\n' '#!/bin/sh' \
        'for pat in $MV_FAIL; do case "$1" in *"$pat"*) echo "mv: stub failure on $1" >&2; exit 1;; esac; done' \
        "exec $realmv \"\$@\"" > "$t/bin/mv"
    chmod +x "$t/bin/mv"
    if GEN=4 MV_FAIL=".fetch." PATH="$t/bin:$PATH" fc > "$t/4.log" 2>&1; then
        echo "FAIL  fetch-config: exit 0 although the new set could not be put in place"; fail=1
    elif [ "$(sum)" = "$before" ] && [ -z "$(ls -d "$t"/out.* 2>/dev/null)" ] && grep -q 'previous output is back in place' "$t/4.log"; then
        echo "ok    fetch-config: a failed publish puts the previous set back"
    else
        echo "FAIL  fetch-config: previous set lost after a failed publish"; sed 's/^/    /' "$t/4.log" | head -5; ls -la "$t" | sed 's/^/    /' | head -8; fail=1
    fi
    # and when even that fails, the previous set is kept where it is and the path is printed
    if GEN=5 MV_FAIL=".fetch. /prev" PATH="$t/bin:$PATH" fc > "$t/5.log" 2>&1; then
        echo "FAIL  fetch-config: exit 0 although nothing could be moved"; fail=1
    else
        kept=$(sed -n 's/.*it is in \(.*\)$/\1/p' "$t/5.log")
        if [ -n "$kept" ] && [ "$(cd "$kept" && cat daos_agent.yml certs/daosCA.crt certs/agent.crt certs/agent.key | cksum)" = "$before" ]; then
            echo "ok    fetch-config: when the previous set cannot go back it is kept and its path printed"
        else
            echo "FAIL  fetch-config: previous set not kept after a failed restore"; sed 's/^/    /' "$t/5.log" | head -5; fail=1
        fi
    fi
fi
exit $fail
