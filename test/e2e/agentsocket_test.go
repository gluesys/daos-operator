//go:build e2e

// SPDX-License-Identifier: Apache-2.0
// Copyright 2026 Gluesys Co., Ltd.

package e2e

import (
	"fmt"
	"path/filepath"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// agentSocketCase is Tier 1 case 18 (daos-csi StorageClass type agent-socket): a pod that links
// libdaos itself gets the node agent's socket from a PVC, without a hostPath, and reaches the
// system through it, whether the claim comes from the class or from a PersistentVolume an
// administrator made for one namespace. It needs the node agent, which case 16 enables: run it
// after case 16.
func agentSocketCase() {
	sel := envOr("E2E_CLIENT_SELECTOR", "daos.gluesys.com/client=true")
	k, v, _ := strings.Cut(sel, "=")

	By("turning on agent socket volumes")
	run("helm", "upgrade", release, filepath.Join(repoRoot, "charts", "daos-operator"), "-n", ns, "--reuse-values",
		"--set", "csi.agentSocketVolume.enabled=true")
	const ds = "daos-csi-node"
	kubectl("rollout", "status", "daemonset/"+ds, "--timeout=5m")
	Expect(jsonpath("daemonset", ds, ".spec.template.spec.containers[*].args")).To(ContainSubstring("--agent-socket-dir="))
	Expect(jsonpath("storageclass", "daos-agent", ".parameters.type")).To(Equal("agent-socket"))

	By("creating a pool to query")
	apply(`apiVersion: daos.gluesys.com/v1alpha1
kind: DaosPool
metadata: {name: e2eagent}
spec: {systemRef: daos, size: ` + poolSize() + `, redundancyFactor: 0}`)
	Eventually(func() string {
		return jsonpath("daospool", "e2eagent", `.status.conditions[?(@.type=="Ready")].status`)
	}).
		WithTimeout(5 * time.Minute).Should(Equal("True"))
	DeferCleanup(func() {
		_, _ = kubectlE("delete", "pod", "e2e-agent", "--wait=true", "--timeout=3m")
		_, _ = kubectlE("delete", "pvc", "e2e-agent", "--wait=true", "--timeout=3m")
		kubectl("annotate", "daospool", "e2eagent", "daos.gluesys.com/destroy-approved=true", "--overwrite")
		kubectl("delete", "daospool", "e2eagent", "--wait=false")
		waitGone("daospool", "e2eagent", 12*time.Minute)
	})

	By("a pod with the socket from a PVC queries the pool through libdaos")
	apply(`apiVersion: v1
kind: PersistentVolumeClaim
metadata: {name: e2e-agent}
spec:
  accessModes: [ReadWriteMany]
  storageClassName: daos-agent
  resources: {requests: {storage: 1Mi}}`)
	Eventually(func() string { return jsonpath("pvc", "e2e-agent", ".status.phase") }).WithTimeout(2 * time.Minute).Should(Equal("Bound"))
	pv := jsonpath("pvc", "e2e-agent", ".spec.volumeName")
	Expect(jsonpath("pv", pv, ".spec.csi.volumeHandle")).To(HavePrefix("agent-socket:"))
	Expect(kubectl("get", "daoscontainer", "-o", "name")).To(BeEmpty(), "an agent socket volume makes no DaosContainer")
	agentSocketPod("e2e-agent", "e2e-agent", fmt.Sprintf("{%q: %q}", k, v))

	// Without the class nobody can make such a claim; an administrator gives the socket to one
	// namespace with a PersistentVolume whose claimRef names the claim that may take it.
	By("without the class, a PersistentVolume serves only the claim its claimRef names")
	const static, other = "e2e-agent-static", "e2e-agent-other"
	run("helm", "upgrade", release, filepath.Join(repoRoot, "charts", "daos-operator"), "-n", ns, "--reuse-values",
		"--set", "csi.agentSocketVolume.storageClass.create=false")
	waitGone("storageclass", "daos-agent", time.Minute)
	kubectl("rollout", "status", "daemonset/"+ds, "--timeout=5m")
	DeferCleanup(func() {
		_, _ = kubectlE("delete", "pod", static, "--ignore-not-found", "--wait=true", "--timeout=3m")
		_, _ = kubectlE("delete", "pvc", static, "--ignore-not-found", "--wait=true", "--timeout=3m")
		_, _ = kubectlE("delete", "namespace", other, "--ignore-not-found", "--wait=true", "--timeout=3m")
		_, _ = kubectlE("delete", "pv", static, "--ignore-not-found", "--wait=true", "--timeout=3m")
	})
	// nodeAffinity: the scheduler then places the pod where the agent runs, without a nodeSelector
	apply(fmt.Sprintf(`apiVersion: v1
kind: PersistentVolume
metadata: {name: %[1]s}
spec:
  capacity: {storage: 1Mi}
  accessModes: [ReadWriteMany]
  persistentVolumeReclaimPolicy: Retain
  storageClassName: ""
  claimRef: {namespace: %[2]s, name: %[1]s}
  csi:
    driver: daos.csi.gluesys.com
    volumeHandle: "agent-socket:%[1]s"
    volumeAttributes: {type: agent-socket}
  nodeAffinity:
    required:
      nodeSelectorTerms:
        - matchExpressions: [{key: %[3]q, operator: In, values: [%[4]q]}]`, static, ns, k, v))
	claim := fmt.Sprintf(`apiVersion: v1
kind: PersistentVolumeClaim
metadata: {name: %[1]s}
spec:
  accessModes: [ReadWriteMany]
  storageClassName: ""
  volumeName: %[1]s
  resources: {requests: {storage: 1Mi}}`, static)
	kubectl("create", "namespace", other)
	applyIn(other, claim)
	// wait until the controller has judged the claim: it is Pending before that too
	Eventually(func() string {
		out, _ := runE("kubectl", "-n", other, "get", "events", "--field-selector", "involvedObject.name="+static, "-o", "jsonpath={.items[*].message}")
		return out
	}).WithTimeout(2 * time.Minute).Should(ContainSubstring("already bound to a different claim"))
	Consistently(func() string {
		out, err := runE("kubectl", "-n", other, "get", "pvc", static, "-o", "jsonpath={.status.phase}")
		Expect(err).NotTo(HaveOccurred(), out)
		return strings.TrimSpace(out)
	}).WithTimeout(30*time.Second).Should(Equal("Pending"), "a claim in another namespace took the PersistentVolume")
	apply(claim)
	Eventually(func() string { return jsonpath("pvc", static, ".status.phase") }).WithTimeout(2 * time.Minute).Should(Equal("Bound"))
	agentSocketPod(static, static, "{}")
}

// agentSocketPod runs a pod that has the node agent's socket from the claim and nothing else of
// DAOS, and expects it to reach pool e2eagent.
func agentSocketPod(name, claim, nodeSelector string) {
	GinkgoHelper()
	// the agent's network (spec.clientAgent.hostNetwork defaults to the host's) and its nodes
	// readOnly on the claim: without it the kubelet has the runtime relabel the volume on an
	// SELinux node, which fails on the read-only mount and the container is never created
	apply(fmt.Sprintf(`apiVersion: v1
kind: Pod
metadata: {name: %s}
spec:
  restartPolicy: Never
  hostNetwork: true
  dnsPolicy: ClusterFirstWithHostNet
  nodeSelector: %s
  containers:
    - name: c
      image: %s
      command: [sh, -c, %q]
      volumeMounts: [{name: agent, mountPath: /var/run/daos_agent}]
  volumes: [{name: agent, persistentVolumeClaim: {claimName: %s, readOnly: true}}]`, name, nodeSelector,
		jsonpath("daossystem", sysName, ".spec.images.client"),
		`set -e
test -S /var/run/daos_agent/daos_agent.sock
if touch /var/run/daos_agent/x 2>/dev/null; then echo "WRITABLE"; exit 1; fi
daos pool query e2eagent
echo AGENT-OK`, claim))
	Eventually(func() string { return jsonpath("pod", name, ".status.phase") }).WithTimeout(5 * time.Minute).
		Should(BeElementOf("Succeeded", "Failed"))
	logs := kubectl("logs", name)
	Expect(jsonpath("pod", name, ".status.phase")).To(Equal("Succeeded"), "pod output:\n%s", tail(logs, 20))
	Expect(logs).To(ContainSubstring("AGENT-OK"))
	Expect(logs).To(MatchRegexp(`Pool [0-9a-f-]{36}`), "pool query printed no pool:\n%s", tail(logs, 20))
}
