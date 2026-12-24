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
// system through it. It needs the node agent, which case 16 enables: run it after case 16.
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
	// the agent's network (spec.clientAgent.hostNetwork defaults to the host's) and its nodes
	// readOnly on the claim: without it the kubelet has the runtime relabel the volume on an
	// SELinux node, which fails on the read-only mount and the container is never created
	apply(fmt.Sprintf(`apiVersion: v1
kind: Pod
metadata: {name: e2e-agent}
spec:
  restartPolicy: Never
  hostNetwork: true
  dnsPolicy: ClusterFirstWithHostNet
  nodeSelector: {%q: %q}
  containers:
    - name: c
      image: %s
      command: [sh, -c, %q]
      volumeMounts: [{name: agent, mountPath: /var/run/daos_agent}]
  volumes: [{name: agent, persistentVolumeClaim: {claimName: e2e-agent, readOnly: true}}]`, k, v,
		jsonpath("daossystem", sysName, ".spec.images.client"),
		`set -e
test -S /var/run/daos_agent/daos_agent.sock
if touch /var/run/daos_agent/x 2>/dev/null; then echo "WRITABLE"; exit 1; fi
daos pool query e2eagent
echo AGENT-OK`))
	Eventually(func() string { return jsonpath("pod", "e2e-agent", ".status.phase") }).WithTimeout(5 * time.Minute).
		Should(BeElementOf("Succeeded", "Failed"))
	logs := kubectl("logs", "e2e-agent")
	Expect(jsonpath("pod", "e2e-agent", ".status.phase")).To(Equal("Succeeded"), "pod output:\n%s", tail(logs, 20))
	Expect(logs).To(ContainSubstring("AGENT-OK"))
	Expect(logs).To(MatchRegexp(`Pool [0-9a-f-]{36}`), "pool query printed no pool:\n%s", tail(logs, 20))
}
