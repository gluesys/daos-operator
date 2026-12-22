//go:build e2e

// SPDX-License-Identifier: Apache-2.0
// Copyright 2026 Gluesys Co., Ltd.

package e2e

import (
	"encoding/json"
	"fmt"
	"os/exec"
	"regexp"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// ilNS is the run's own namespace, outside the release namespace (which the
// interception webhook never sees); interceptionCase sets it.
var ilNS string

// ilClientImage has the /opt/daos-il bundle (daos-images !11). It is the profiles' client image;
// E2E_IL_CLIENT_IMAGE tries another build without editing the profiles.
var ilClientImage = envOr("E2E_IL_CLIENT_IMAGE", "registry.gitlab.gluesys.com/exastor/daos-images/daos-client:2.8.2-exastor-20261222-g536e2ea4")

func applyIn(namespace, manifest string) {
	cmd := exec.Command("kubectl", "-n", namespace, "apply", "-f", "-")
	cmd.Stdin = strings.NewReader(manifest)
	b, err := cmd.CombinedOutput()
	ExpectWithOffset(1, err).NotTo(HaveOccurred(), "kubectl apply\n%s\n%s", manifest, b)
}

// applySecret applies a Secret without putting its manifest or kubectl's output
// (which can echo it) into the failure message: the pull secret holds
// registry credentials.
func applySecret(kubectlBin, namespace, name string, manifest []byte) error {
	cmd := exec.Command(kubectlBin, "-n", namespace, "apply", "-f", "-")
	cmd.Stdin = strings.NewReader(string(manifest))
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("kubectl apply secret %s/%s: %v", namespace, name, err)
	}
	return nil
}

func ilField(pod, path string) string {
	out, _ := kubectlE("-n", ilNS, "get", "pod", pod, "-o", "jsonpath={"+path+"}")
	return strings.TrimSpace(out)
}

// Case 15 (doc/plans/2026-11-19-client-interception.md S2-6, doc/interception.md). The webhook
// injects into a pod that can be a DAOS client and asks for it, the check in the application's
// image decides whether the library is used, and a pod that cannot use it runs on dfuse as before.
// The lane is ofi+tcp, so this covers the decision, the init containers, the agent socket and
// interception itself, not RDMA.
func interceptionCase() {
	Expect(jsonpath("deploy", release, ".spec.template.spec.containers[0].args")).To(ContainSubstring("--interception"),
		"the profile must set interception.enabled")
	sel := envOr("E2E_CLIENT_SELECTOR", "daos.gluesys.com/client=true")
	k, v, _ := strings.Cut(sel, "=")

	By("creating a namespace of this run's own")
	// a fixed name could be someone else's namespace, and the cleanup deletes it
	ilNS = fmt.Sprintf("e2e-il-%d", time.Now().UnixNano()%1_000_000_000)
	if out, err := runE("kubectl", "create", "namespace", ilNS); err != nil {
		Fail("create namespace " + ilNS + ": " + out)
	}
	DeferCleanup(func() { _, _ = runE("kubectl", "delete", "namespace", ilNS, "--wait=true", "--timeout=5m") })

	By("turning the client agent on and using a client image with the bundle")
	before := jsonpath("daossystem", sysName, ".spec.images.client")
	patch, _ := json.Marshal(map[string]any{"spec": map[string]any{
		"images":      map[string]any{"client": ilClientImage},
		"clientAgent": map[string]any{"enabled": true, "nodeSelector": map[string]string{k: v}},
	}})
	kubectl("patch", "daossystem", sysName, "--type", "merge", "-p", string(patch))
	DeferCleanup(func() {
		restore, _ := json.Marshal(map[string]any{"spec": map[string]any{
			"images": map[string]any{"client": before}, "clientAgent": nil}})
		kubectl("patch", "daossystem", sysName, "--type", "merge", "-p", string(restore))
	})
	Eventually(func() string { return condStatus("ClientAgent") }).WithTimeout(5 * time.Minute).Should(Equal("True"))

	By("creating the pool, the pull secret and a volume in the namespace")
	apply(`apiVersion: daos.gluesys.com/v1alpha1
kind: DaosPool
metadata: {name: e2epool}
spec: {systemRef: daos, size: ` + poolSize() + `, redundancyFactor: 0}`)
	Eventually(func() string { return jsonpath("daospool", "e2epool", `.status.conditions[?(@.type=="Ready")].status`) }).
		WithTimeout(5 * time.Minute).Should(Equal("True"))
	DeferCleanup(func() {
		// the volume's container goes with the namespace, before the pool
		_, _ = runE("kubectl", "delete", "namespace", ilNS, "--wait=true", "--timeout=5m")
		Eventually(func() string { out, _ := kubectlE("get", "daoscontainer", "-o", "name"); return strings.TrimSpace(out) }).
			WithTimeout(12*time.Minute).Should(BeEmpty(), "DaosContainer left behind")
		kubectl("annotate", "daospool", "e2epool", "daos.gluesys.com/destroy-approved=true", "--overwrite")
		kubectl("delete", "daospool", "e2epool", "--wait=false")
		waitGone("daospool", "e2epool", 12*time.Minute)
	})
	secret, err := kubectlE("get", "secret", "gitlab-registry", "-o", "json")
	Expect(err).NotTo(HaveOccurred(), "get secret gitlab-registry")
	var s map[string]any
	Expect(json.Unmarshal([]byte(secret), &s)).To(Succeed(), "secret gitlab-registry is not JSON")
	s["metadata"] = map[string]any{"name": "gitlab-registry", "namespace": ilNS}
	b, _ := json.Marshal(s)
	Expect(applySecret("kubectl", ilNS, "gitlab-registry", b)).To(Succeed())
	applyIn(ilNS, `apiVersion: v1
kind: PersistentVolumeClaim
metadata: {name: il-data}
spec:
  accessModes: [ReadWriteMany]
  storageClassName: daos-e2e
  resources: {requests: {storage: 1Gi}}`)
	Eventually(func() string {
		out, _ := kubectlE("-n", ilNS, "get", "pvc", "il-data", "-o", "jsonpath={.status.phase}")
		return out
	}).
		WithTimeout(15 * time.Minute).Should(Equal("Bound"))

	pinned := fmt.Sprintf("nodeSelector: {%q: %q}", k, v)
	// same nodes, but by affinity, which the webhook does not evaluate
	byAffinity := fmt.Sprintf(`affinity:
    nodeAffinity:
      requiredDuringSchedulingIgnoredDuringExecution:
        nodeSelectorTerms: [{matchExpressions: [{key: %q, operator: In, values: [%q]}]}]`, k, v)
	pod := func(name, mode, image string, hostNetwork bool, placement, script string) string {
		return fmt.Sprintf(`apiVersion: v1
kind: Pod
metadata:
  name: %s
  annotations: {daos.gluesys.com/interception: %q, daos.gluesys.com/interception-report: "true"}
spec:
  restartPolicy: Never
  hostNetwork: %t
  dnsPolicy: ClusterFirstWithHostNet
  imagePullSecrets: [{name: gitlab-registry}]
  %s
  containers:
    - name: app
      image: %s
      command: [sh, -c, %q]
      volumeMounts: [{name: d, mountPath: /data}]
  volumes: [{name: d, persistentVolumeClaim: {claimName: il-data}}]`, name, mode, hostNetwork, placement, image, script)
	}
	write := func(dir string) string {
		return "set -e; mkdir -p /data/" + dir + "; dd if=/dev/zero of=/data/" + dir + "/blob bs=1M count=16 status=none; " +
			"for i in 1 2 3; do echo $i > /data/" + dir + "/f$i; done; cat /data/" + dir + "/f3; echo IL-DONE"
	}

	By("starting a compatible pod (pil4dfs-compat), an Alpine pod, a pod-network pod and a pod not pinned to the agent's nodes")
	applyIn(ilNS, pod("il-el9", "pil4dfs-compat", ilClientImage, true, pinned, write("el9")))
	applyIn(ilNS, pod("il-alpine", "ioil", envOr("E2E_ALPINE_IMAGE", "docker.io/library/alpine:3.20"), true, pinned, write("alpine")))
	applyIn(ilNS, pod("il-podnet", "ioil", ilClientImage, false, pinned, write("podnet")))
	applyIn(ilNS, pod("il-unpinned", "ioil", ilClientImage, true, byAffinity, write("unpinned")))

	for _, p := range []string{"il-el9", "il-alpine", "il-podnet", "il-unpinned"} {
		Eventually(func() string { return ilField(p, ".status.phase") }).WithTimeout(10*time.Minute).
			Should(Equal("Succeeded"), "pod %s", p)
		logs, _ := runE("kubectl", "-n", ilNS, "logs", p, "-c", "app")
		Expect(logs).To(ContainSubstring("IL-DONE"), "pod %s", p)
		fmt.Fprintf(GinkgoWriter, "%s: %s | %s\n", p, ilField(p, `.metadata.annotations.daos\.gluesys\.com/interception-result`),
			ilField(p, `.status.initContainerStatuses[?(@.name=="daos-il-check")].state.terminated.message`))
	}

	By("checking the decisions")
	result := func(p string) string {
		return ilField(p, `.metadata.annotations.daos\.gluesys\.com/interception-result`)
	}
	check := func(p string) string {
		return ilField(p, `.status.initContainerStatuses[?(@.name=="daos-il-check")].state.terminated.message`)
	}
	Expect(result("il-el9")).To(Equal("injected/libpil4dfs"))
	Expect(check("il-el9")).To(HavePrefix("injected/libpil4dfs"))
	logs, _ := runE("kubectl", "-n", ilNS, "logs", "il-el9", "-c", "app")
	Expect(logs).To(MatchRegexp(`\[write\s*\]\s*16\b`), "dd's 16 writes must go through libpil4dfs:\n%s", tail(logs, 40))

	Expect(result("il-alpine")).To(Equal("injected/libioil"))
	Expect(check("il-alpine")).To(HavePrefix("skipped/image-incompatible"), "musl cannot load the EL9 bundle")

	Expect(result("il-podnet")).To(HavePrefix("skipped/"))
	Expect(ilField("il-podnet", ".spec.initContainers")).To(BeEmpty(), "a skipped pod is left as it was")
	Expect(regexp.MustCompile(`LD_PRELOAD`).MatchString(ilField("il-podnet", ".spec.containers[0].env"))).To(BeFalse())

	Expect(result("il-unpinned")).To(Equal("skipped/agent-placement"), "the agent has a nodeSelector the pod does not carry")
	Expect(ilField("il-unpinned", ".spec.initContainers")).To(BeEmpty())
	Expect(ilField("il-unpinned", ".spec.volumes")).NotTo(ContainSubstring("hostPath"))

	accountUIDCase(pod, pinned)
}

// Part of case 15 (operator #40). A pod running as an account UID cannot take
// dfuse's pool handle (dfuse answers that ioctl only for its own UID), so
// libioil connects to the pool itself, and the agent has to build the
// credential from a UID its container does not know. Without
// spec.client.clientUserMap that fails and libioil quietly leaves the file on
// dfuse; with a map whose names the ACLs grant, the reads are intercepted; a
// map to a name the ACLs do not grant falls back again.
func accountUIDCase(pod func(name, mode, image string, hostNetwork bool, placement, script string) string, pinned string) {
	read := "set -e; id; ls -ln /data/uid; cat /data/uid/blob > /dev/null; echo IL-DONE"
	asUser := func(name string) string {
		return strings.Replace(pod(name, "ioil", ilClientImage, true, pinned, read),
			"  restartPolicy: Never\n", "  restartPolicy: Never\n  securityContext: {runAsUser: 1001, runAsGroup: 1001}\n", 1)
	}
	// setMap replaces the whole map: a merge patch keeps keys it does not name,
	// so each key the previous call set and this one does not is sent as null.
	// It returns once every node agent runs a config that has exactly these keys.
	var prev []string
	setMap := func(m map[string]any) {
		cm := map[string]any{}
		for _, k := range prev {
			cm[k] = nil
		}
		prev = nil
		for k, v := range m {
			cm[k] = v
			prev = append(prev, k)
		}
		var val any = cm
		if len(m) == 0 {
			val = nil
		}
		patch, _ := json.Marshal(map[string]any{"spec": map[string]any{"client": map[string]any{"clientUserMap": val}}})
		kubectl("patch", "daossystem", sysName, "--type", "merge", "-p", string(patch))
		want := func(cfg string) bool {
			if len(m) == 0 {
				return !strings.Contains(cfg, "client_user_map")
			}
			for _, k := range []string{"default", "1001"} {
				_, set := m[k]
				if strings.Contains(cfg, fmt.Sprintf("    %q:\n", k)) != set {
					return false
				}
			}
			return true
		}
		// the config the DaemonSet's pod template mounts (a hash-named version), not the shared one
		Eventually(func() bool {
			name, _ := kubectlE("get", "daemonset", sysName+"-agent", "-o", `jsonpath={.spec.template.spec.volumes[?(@.name=="agentcfg")].configMap.name}`)
			cfg, _ := kubectlE("get", "configmap", strings.TrimSpace(name), "-o", `jsonpath={.data.daos_agent\.yml}`)
			return want(cfg)
		}).WithTimeout(3*time.Minute).Should(BeTrue(), "agent config for %v", m)
		// and every pod of that template is up
		Eventually(func() bool {
			st, _ := kubectlE("get", "daemonset", sysName+"-agent", "-o",
				`jsonpath={.metadata.generation} {.status.observedGeneration} {.status.desiredNumberScheduled} {.status.updatedNumberScheduled} {.status.numberAvailable}`)
			f := strings.Fields(st)
			return len(f) == 5 && f[0] == f[1] && f[2] == f[3] && f[3] == f[4] && f[2] != "0"
		}).WithTimeout(5*time.Minute).Should(BeTrue(), "agent rollout")
		Eventually(func() string { return condStatus("ClientAgent") }).WithTimeout(5 * time.Minute).Should(Equal("True"))
	}
	DeferCleanup(func() { setMap(nil) })
	runPod := func(name string) string {
		applyIn(ilNS, asUser(name))
		Eventually(func() string { return ilField(name, ".status.phase") }).WithTimeout(10*time.Minute).
			Should(BeElementOf("Succeeded", "Failed"), "pod %s", name)
		logs, _ := runE("kubectl", "-n", ilNS, "logs", name, "-c", "app")
		Expect(ilField(name, ".status.phase")).To(Equal("Succeeded"), "pod %s must read through dfuse at least:\n%s", name, tail(logs, 20))
		Expect(logs).To(ContainSubstring("uid=1001"), "pod %s", name)
		Expect(logs).To(ContainSubstring("IL-DONE"), "pod %s", name)
		Expect(ilField(name, `.metadata.annotations.daos\.gluesys\.com/interception-result`)).To(Equal("injected/libioil"))
		fmt.Fprintf(GinkgoWriter, "%s:\n%s\n", name, tail(logs, 20))
		return logs
	}
	By("a root pod leaves a file every UID may read")
	applyIn(ilNS, pod("il-uid-seed", "off", ilClientImage, true, pinned,
		"set -e; mkdir -p /data/uid; dd if=/dev/zero of=/data/uid/blob bs=1M count=16 status=none; "+
			"chmod 0755 /data/uid; chmod 0644 /data/uid/blob; ls -ln /data/uid; echo IL-DONE"))
	Eventually(func() string { return ilField("il-uid-seed", ".status.phase") }).WithTimeout(10 * time.Minute).Should(Equal("Succeeded"))

	By("a volume from a StorageClass with rootUID/rootGID/rootMode belongs to that account (csi!7)")
	applyIn(ilNS, `apiVersion: v1
kind: PersistentVolumeClaim
metadata: {name: il-owned}
spec:
  accessModes: [ReadWriteMany]
  storageClassName: daos-e2e-owner
  resources: {requests: {storage: 1Gi}}`)
	owned := strings.Replace(asUser("il-uid-owned"), "claimName: il-data", "claimName: il-owned", 1)
	owned = strings.Replace(owned, read, "set -e; id; stat -c 'root %u:%g %a' /data; echo ok > /data/mine; stat -c 'file %u:%g' /data/mine; echo IL-DONE", 1)
	owned = strings.Replace(owned, `interception: "ioil"`, `interception: "off"`, 1)
	applyIn(ilNS, owned)
	Eventually(func() string { return ilField("il-uid-owned", ".status.phase") }).WithTimeout(15 * time.Minute).
		Should(BeElementOf("Succeeded", "Failed"))
	ownedLogs, _ := runE("kubectl", "-n", ilNS, "logs", "il-uid-owned", "-c", "app")
	fmt.Fprintf(GinkgoWriter, "il-uid-owned:\n%s\n", ownedLogs)
	Expect(ownedLogs).To(ContainSubstring("root 1001:1001 2770"), "the driver set the root owner and mode, setgid kept after chown")
	Expect(ownedLogs).To(ContainSubstring("file 1001:1001"), "UID 1001 writes its own volume")

	By("an account UID without a map: no credential, libioil leaves the reads on dfuse")
	logs := runPod("il-uid-nomap")
	Expect(logs).NotTo(ContainSubstring("[libioil] Intercepting read"), "no credential, so no pool handle")

	By("mapping UID 1001 to the pool owner's principals: the reads are intercepted")
	setMap(map[string]any{"1001": map[string]any{"user": "root", "group": "root"}})
	logs = runPod("il-uid-map")
	Expect(logs).To(ContainSubstring("[libioil] Intercepting read"), "a mapped UID connects with the mapped names")

	By("mapping to names the ACLs do not grant: the pool refuses, libioil falls back again")
	setMap(map[string]any{"default": map[string]any{"user": "nobody", "group": "nobody"}})
	logs = runPod("il-uid-nobody")
	Expect(logs).NotTo(ContainSubstring("[libioil] Intercepting read"), "nobody@ is not in the default pool ACL")

	hostSSSDCase(runPod, func() { setMap(nil) }, pinned)
}

// sssAgentImage has the sssd NSS module (daos-images !15). It is the profiles' agent image;
// E2E_SSS_AGENT_IMAGE tries another build without editing the profiles.
var sssAgentImage = envOr("E2E_SSS_AGENT_IMAGE", "registry.gitlab.gluesys.com/exastor/daos-images/daos-agent:2.8.2-exastor-20261222-g536e2ea4")

// Part of case 15 (spec.clientAgent.hostSSSD). The accounts of a site live in
// a directory the node reaches through sssd, not in the agent's /etc/passwd.
// A stand-in sssd on the agent's nodes knows UID 1001 as e2esss, member of
// e2egrp, and the pool and the volume grant that group. The agent learns the
// names only once hostSSSD mounts the node's sssd pipes into it: before that
// the reads stay on dfuse, after it they are intercepted -- with no
// clientUserMap, and through a group the pod's own GID does not name.
func hostSSSDCase(runPod func(name string) string, clearMap func(), pinned string) {
	By("no map, and a stand-in sssd on the agent's nodes that knows UID 1001")
	clearMap()
	applyIn(ilNS, fmt.Sprintf(`apiVersion: apps/v1
kind: DaemonSet
metadata: {name: il-sssd}
spec:
  selector: {matchLabels: {app: il-sssd}}
  template:
    metadata: {labels: {app: il-sssd}}
    spec:
      %s
      terminationGracePeriodSeconds: 20
      containers:
        - name: sssd
          image: %s
          command: [sh, -c, %q]
          readinessProbe:
            exec: {command: [sh, -c, "getent -s sss passwd 1001 | grep -q ^e2esss:"]}
            periodSeconds: 5
          volumeMounts: [{name: pipes, mountPath: /var/lib/sss/pipes}]
      volumes: [{name: pipes, hostPath: {path: /var/lib/sss/pipes, type: DirectoryOrCreate}}]`,
		pinned, envOr("E2E_SSSD_IMAGE", "quay.io/rockylinux/rockylinux:9"), sssdScript))
	DeferCleanup(func() {
		// before the namespace goes: the stand-in removes its sockets from the node when it stops
		_, _ = runE("kubectl", "-n", ilNS, "delete", "daemonset", "il-sssd", "--wait=true", "--timeout=2m")
		Eventually(func() string {
			out, _ := runE("kubectl", "-n", ilNS, "get", "pods", "-l", "app=il-sssd", "-o", "name")
			return strings.TrimSpace(out)
		}).WithTimeout(2 * time.Minute).Should(BeEmpty())
	})
	Eventually(func() bool {
		st, _ := runE("kubectl", "-n", ilNS, "get", "daemonset", "il-sssd", "-o",
			`jsonpath={.status.desiredNumberScheduled} {.status.numberReady}`)
		f := strings.Fields(st)
		return len(f) == 2 && f[0] == f[1] && f[0] != "0"
	}).WithTimeout(10*time.Minute).Should(BeTrue(), "stand-in sssd on every agent node")

	By("granting the account's group on the pool and on the volume")
	// daos-csi keeps the volume's DaosContainer in the driver's namespace (ns, where
	// the pool is), not in the PVC's, and names it in the volume context
	pv := strings.TrimSpace(run("kubectl", "-n", ilNS, "get", "pvc", "il-data", "-o", "jsonpath={.spec.volumeName}"))
	cont := jsonpath("pv", pv, ".spec.csi.volumeAttributes.crName")
	Expect(cont).NotTo(BeEmpty(), "daos-csi names the DaosContainer in the volume context")
	Expect(jsonpath("pv", pv, ".spec.csi.volumeAttributes.namespace")).To(Equal(ns), "the DaosContainer's namespace")
	for _, g := range []struct{ kind, name, acl string }{
		{"daospool", "e2epool", `["A::OWNER@:rw","A:G:GROUP@:rw","A:G:e2egrp@:rw"]`},
		{"daoscontainer", cont, `["A::OWNER@:rwdtTaAo","A:G:GROUP@:rwtT","A:G:e2egrp@:rwtT"]`},
	} {
		kubectl("patch", g.kind, g.name, "--type", "merge", "-p", `{"spec":{"acl":`+g.acl+`}}`)
		Eventually(func() string {
			return jsonpath(g.kind, g.name, ".status.appliedACLHash") + "/" + jsonpath(g.kind, g.name, ".status.operation")
		}).WithTimeout(5*time.Minute).Should(MatchRegexp(`^.+/$`), "%s/%s ACL written", g.kind, g.name)
	}

	By("an agent that does not ask the node's sssd: no name for the UID, the reads stay on dfuse")
	logs := runPod("il-uid-nosss")
	Expect(logs).NotTo(ContainSubstring("[libioil] Intercepting read"), "the agent's own /etc/passwd has no UID 1001")

	By("hostSSSD: the agent names the UID and its groups through the node's sssd, the reads are intercepted")
	before := jsonpath("daossystem", sysName, ".spec.images.agent")
	patch, _ := json.Marshal(map[string]any{"spec": map[string]any{
		"images": map[string]any{"agent": sssAgentImage}, "clientAgent": map[string]any{"hostSSSD": true}}})
	kubectl("patch", "daossystem", sysName, "--type", "merge", "-p", string(patch))
	DeferCleanup(func() {
		restore, _ := json.Marshal(map[string]any{"spec": map[string]any{
			"images": map[string]any{"agent": before}, "clientAgent": map[string]any{"hostSSSD": nil}}})
		kubectl("patch", "daossystem", sysName, "--type", "merge", "-p", string(restore))
	})
	Eventually(func() string {
		return jsonpath("daemonset", sysName+"-agent", `.spec.template.spec.volumes[?(@.name=="sss-pipes")].hostPath.path`)
	}).WithTimeout(3 * time.Minute).Should(Equal("/var/lib/sss/pipes"))
	Eventually(func() bool {
		st, _ := kubectlE("get", "daemonset", sysName+"-agent", "-o",
			`jsonpath={.metadata.generation} {.status.observedGeneration} {.status.desiredNumberScheduled} {.status.updatedNumberScheduled} {.status.numberAvailable}`)
		f := strings.Fields(st)
		return len(f) == 5 && f[0] == f[1] && f[2] == f[3] && f[3] == f[4] && f[2] != "0"
	}).WithTimeout(8*time.Minute).Should(BeTrue(), "agent rollout")
	Eventually(func() string { return condStatus("ClientAgent") }).WithTimeout(5 * time.Minute).Should(Equal("True"))
	logs = runPod("il-uid-sss")
	Expect(logs).To(ContainSubstring("[libioil] Intercepting read"), "e2esss is in e2egrp, which the pool and the volume grant")
}

// sssdScript runs sssd over the container's own passwd and group files (the
// proxy provider), which stands in for a directory. It refuses a node that
// has an sssd of its own, and takes its sockets away when it stops.
const sssdScript = `set -e
p=/var/lib/sss/pipes
if [ -e $p/nss ]; then echo "$p/nss exists: this node has an sssd (or a stand-in left its socket)"; exit 1; fi
dnf -y -q install sssd-common sssd-proxy sssd-client
groupadd -g 1001 e2esss; groupadd -g 30001 e2egrp; useradd -u 1001 -g 1001 -G e2egrp e2esss
printf '[sssd]\nservices = nss\ndomains = proxy\n[nss]\n[domain/proxy]\nid_provider = proxy\nproxy_lib_name = files\nproxy_pam_target = none\nauth_provider = none\n' > /etc/sssd/sssd.conf
chmod 600 /etc/sssd/sssd.conf
sssd -i -d 2 &
trap 'kill $! 2>/dev/null; wait; rm -rf $p/nss $p/private; exit 0' TERM INT
wait`
