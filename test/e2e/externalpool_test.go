//go:build e2e

// SPDX-License-Identifier: Apache-2.0
// Copyright 2026 Gluesys Co., Ltd.

package e2e

import (
	"encoding/json"
	"fmt"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

const (
	// The DAOS label of the pool "someone else" creates: capitals and an underscore, which
	// metadata.name cannot carry, so spec.label is exercised (FlexA console labels look like this).
	extLabel = "E2E_Ext"
	extName  = "e2e-ext"
)

// dmgOnce runs one dmg command against the suite's system from a throwaway pod, the way an
// administrator outside Kubernetes would (FlexA's console, a shell on a server), and returns
// its output. It fails the spec when dmg fails.
func dmgOnce(name string, args ...string) string {
	admin := jsonpath("daossystem", sysName, ".spec.images.admin")
	Expect(admin).NotTo(BeEmpty())
	cmd, _ := json.Marshal(append([]string{"dmg", "-o", "/etc/daos/daos_control.yml"}, args...))
	_, _ = kubectlE("delete", "pod", name, "--wait=true", "--timeout=1m")
	apply(fmt.Sprintf(`apiVersion: v1
kind: Pod
metadata: {name: %s}
spec:
  restartPolicy: Never
  hostNetwork: true
  nodeSelector: {daos.gluesys.com/role: storage}
  containers:
    - name: c
      image: %s
      command: %s
      volumeMounts: [{name: ctl, mountPath: /etc/daos}]
  volumes: [{name: ctl, configMap: {name: %s-control}}]`, name, admin, cmd, sysName))
	Eventually(func() string { return jsonpath("pod", name, ".status.phase") }).WithTimeout(5 * time.Minute).
		Should(Or(Equal("Succeeded"), Equal("Failed")))
	out, _ := kubectlE("logs", name)
	ExpectWithOffset(1, jsonpath("pod", name, ".status.phase")).To(Equal("Succeeded"), "dmg %s\n%s", strings.Join(args, " "), out)
	_, _ = kubectlE("delete", "pod", name, "--wait=false")
	return out
}

// extProp reads one pool property as dmg reports it (the source of truth, not the operator's status).
func extProp(prop string) string {
	out := dmgOnce("e2e-ext-getprop", "-j", "pool", "get-prop", extLabel, prop)
	var env struct {
		Response []struct{ Name, Value string } `json:"response"`
	}
	Expect(json.Unmarshal([]byte(out[strings.Index(out, "{"):]), &env)).To(Succeed(), out)
	for _, p := range env.Response {
		if p.Name == prop {
			return p.Value
		}
	}
	Fail("dmg pool get-prop returned no " + prop + ":\n" + out)
	return ""
}

// forbiddenPoolJobs lists the Job events of pool operations started for the external pool.
// Finished Jobs are deleted once read, but their events stay (an hour by default).
func forbiddenPoolJobs() []string {
	out := kubectl("get", "events", "--field-selector", "involvedObject.kind=Job",
		"-o", "jsonpath={range .items[*]}{.involvedObject.name}{\"\\n\"}{end}")
	var bad []string
	for _, j := range strings.Fields(out) {
		if strings.HasPrefix(j, "pool-"+extName+"-dmg-") && !strings.HasSuffix(j, "-dmg-query") {
			bad = append(bad, j)
		}
	}
	return bad
}

// externalPoolCase: a pool someone else manages (DaosPool.spec.external, !140). The operator
// reads it into status and serves volumes from it, and never creates, changes or destroys it.
// Checked on FlexA DAOS by hand on 2026-11-29 (XaCI5-21 + lane A); this keeps it checked.
func externalPoolCase() {
	sel := envOr("E2E_CLIENT_SELECTOR", "daos.gluesys.com/client=true")
	k, v, _ := strings.Cut(sel, "=")

	By("creating a DAOS pool outside the operator, with settings the operator would not choose")
	// reintegration data_sync and self_heal exclude;rebuild: a managed pool would be set back to
	// incremental (ReintegrationModeDrift). Created by dmg, so no DaosPool owns it.
	dmgOnce("e2e-ext-create", "pool", "create", "-z", poolSize()+"B", "-P", "rd_fac:0,reintegration:data_sync", extLabel)
	DeferCleanup(func() {
		_, _ = kubectlE("delete", "pod", "e2e-ext-writer", "e2e-ext-reader", "--wait=true", "--timeout=3m")
		_, _ = kubectlE("delete", "pvc", "e2e-ext", "--wait=true", "--timeout=3m")
		_, _ = runE("kubectl", "delete", "storageclass", "daos-e2e-ext", "--ignore-not-found")
		if _, err := kubectlE("get", "daospool", extName); err == nil {
			_, _ = kubectlE("delete", "daospool", extName, "--wait=false")
			waitGone("daospool", extName, 5*time.Minute)
		}
		// the operator never destroys it: whoever created it does
		dmgOnce("e2e-ext-destroy", "pool", "destroy", "--recursive", "--force", extLabel)
	})
	// self_heal is not accepted at create (DER_INVAL, see the controller's kvcache path): set it after
	dmgOnce("e2e-ext-setprop", "pool", "set-prop", extLabel, "self_heal:exclude;rebuild")

	By("referencing it with spec.external and spec.label")
	apply(fmt.Sprintf(`apiVersion: daos.gluesys.com/v1alpha1
kind: DaosPool
metadata: {name: %s}
spec: {systemRef: %s, external: true, label: %s}`, extName, sysName, extLabel))
	Eventually(func() string { return jsonpath("daospool", extName, `.status.conditions[?(@.type=="Ready")].status`) }).
		WithTimeout(5 * time.Minute).Should(Equal("True"))
	Expect(jsonpath("daospool", extName, `.status.conditions[?(@.type=="Ready")].message`)).To(ContainSubstring("read only"))
	Expect(jsonpath("daospool", extName, ".status.label")).To(Equal(extLabel), "daos-csi mounts by status.label and uuid")
	Expect(jsonpath("daospool", extName, ".status.uuid")).NotTo(BeEmpty())
	Expect(jsonpath("daospool", extName, ".status.reintegrationMode")).To(Equal("data_sync"))
	Expect(jsonpath("daospool", extName, ".status.selfHeal")).To(Equal("exclude;rebuild"))

	By("changing the pool outside the operator: status follows, nothing is set back")
	dmgOnce("e2e-ext-setprop", "pool", "set-prop", extLabel, "reintegration:no_data_sync,self_heal:exclude")
	Eventually(func() string {
		return jsonpath("daospool", extName, ".status.reintegrationMode") + " " + jsonpath("daospool", extName, ".status.selfHeal")
	}).WithTimeout(3 * time.Minute).Should(Equal("no_data_sync exclude"))
	// two more query rounds (poolRequeueWait 30 s) in which a managed pool would be corrected
	time.Sleep(75 * time.Second)
	Expect(extProp("reintegration")).To(Equal("no_data_sync"))
	Expect(extProp("self_heal")).To(Equal("exclude"))
	dmgOnce("e2e-ext-setprop", "pool", "set-prop", extLabel, "reintegration:data_sync") // a writable pool again
	Eventually(func() string { return jsonpath("daospool", extName, ".status.reintegrationMode") }).
		WithTimeout(3 * time.Minute).Should(Equal("data_sync"))

	By("serving a volume from it")
	var sc map[string]any
	Expect(json.Unmarshal([]byte(run("kubectl", "get", "storageclass", "daos-e2e", "-o", "json")), &sc)).To(Succeed())
	params := sc["parameters"].(map[string]any)
	params["pool"] = extName
	sc["metadata"] = map[string]any{"name": "daos-e2e-ext"}
	b, _ := json.Marshal(sc)
	apply(string(b))
	apply(`apiVersion: v1
kind: PersistentVolumeClaim
metadata: {name: e2e-ext}
spec:
  accessModes: [ReadWriteMany]
  storageClassName: daos-e2e-ext
  resources: {requests: {storage: 1Gi}}`)
	client := jsonpath("daossystem", sysName, ".spec.images.client")
	pod := func(name, script string) string {
		return fmt.Sprintf(`apiVersion: v1
kind: Pod
metadata: {name: %s}
spec:
  restartPolicy: Never
  nodeSelector: {%q: %q}
  containers:
    - name: c
      image: %s
      command: [sh, -c, %q]
      volumeMounts: [{name: d, mountPath: /data}]
  volumes: [{name: d, persistentVolumeClaim: {claimName: e2e-ext}}]`, name, k, v, client, script)
	}
	Eventually(func() string { return jsonpath("pvc", "e2e-ext", ".status.phase") }).WithTimeout(15 * time.Minute).Should(Equal("Bound"))
	apply(pod("e2e-ext-writer", "set -e; head -c 16777216 /dev/urandom > /data/blob; sha256sum /data/blob > /data/blob.sha256; df -h /data | tail -1; echo WROTE"))
	Eventually(func() string { return jsonpath("pod", "e2e-ext-writer", ".status.phase") }).WithTimeout(5 * time.Minute).Should(Equal("Succeeded"))
	Expect(kubectl("logs", "e2e-ext-writer")).To(And(ContainSubstring("WROTE"), ContainSubstring("dfuse")))
	apply(pod("e2e-ext-reader", "set -e; sha256sum -c /data/blob.sha256 && echo CHECKSUM_OK"))
	Eventually(func() string { return jsonpath("pod", "e2e-ext-reader", ".status.phase") }).WithTimeout(5 * time.Minute).Should(Equal("Succeeded"))
	Expect(kubectl("logs", "e2e-ext-reader")).To(ContainSubstring("CHECKSUM_OK"))
	kubectl("delete", "pod", "e2e-ext-writer", "e2e-ext-reader", "--wait=true", "--timeout=3m")
	kubectl("delete", "pvc", "e2e-ext", "--wait=true", "--timeout=3m")
	Eventually(func() string { out, _ := kubectlE("get", "daoscontainer", "-o", "name"); return strings.TrimSpace(out) }).
		WithTimeout(12*time.Minute).Should(BeEmpty(), "DaosContainer left behind")

	By("deleting the DaosPool with destroy-approved: only the reference goes")
	kubectl("annotate", "daospool", extName, "daos.gluesys.com/destroy-approved=true", "--overwrite")
	kubectl("delete", "daospool", extName, "--wait=false")
	waitGone("daospool", extName, 3*time.Minute)
	Expect(run("kubectl", "get", "events", "-A", "--field-selector", "involvedObject.kind=DaosPool,involvedObject.name="+extName,
		"-o", "jsonpath={.items[*].reason}")).To(ContainSubstring("DestroyRefused"))
	Expect(dmgOnce("e2e-ext-list", "pool", "list")).To(ContainSubstring(extLabel), "the external pool must still exist in DAOS")
	Expect(forbiddenPoolJobs()).To(BeEmpty(), "only dmg pool query may run on an external pool")
}
