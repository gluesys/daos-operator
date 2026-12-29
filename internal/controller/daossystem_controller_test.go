/*
SPDX-License-Identifier: Apache-2.0
Copyright 2026 Gluesys Co., Ltd.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package controller

import (
	"context"
	"fmt"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	daosv1alpha1 "github.com/gluesys/daos-operator/api/v1alpha1"
	"github.com/gluesys/daos-operator/internal/dmg"
	"github.com/gluesys/daos-operator/internal/render"
)

func mkNode(ctx context.Context, name, ip string, ann map[string]string) {
	n := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: name,
		Labels: map[string]string{daosv1alpha1.LabelRole: "storage"}, Annotations: ann}}
	Expect(k8sClient.Create(ctx, n)).To(Succeed())
	n.Status.Addresses = []corev1.NodeAddress{{Type: corev1.NodeInternalIP, Address: ip}}
	Expect(k8sClient.Status().Update(ctx, n)).To(Succeed())
}

// agentConfigOf fetches the ConfigMap a client agent DaemonSet mounts as its config.
func agentConfigOf(ctx context.Context, ds *appsv1.DaemonSet) *corev1.ConfigMap {
	for _, v := range ds.Spec.Template.Spec.Volumes {
		if v.Name == "agentcfg" {
			cm := &corev1.ConfigMap{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: ds.Namespace, Name: v.ConfigMap.Name}, cm)).To(Succeed())
			return cm
		}
	}
	Fail("client agent DaemonSet has no agentcfg volume")
	return nil
}

var _ = Describe("DaosSystem Controller", func() {
	ctx := context.Background()
	const sysName = "t1"
	nn := types.NamespacedName{Name: sysName}

	BeforeEach(func() {
		mkNode(ctx, "n1", "10.0.0.1", map[string]string{
			daosv1alpha1.AnnotationFabricIface: "ens2",
			daosv1alpha1.AnnotationBdevList:    "0000:03:00.0,0000:04:00.0",
			daosv1alpha1.AnnotationBdevDSN:     "0000:03:00.0=DSN1,0000:04:00.0=DSN2"})
		mkNode(ctx, "n2", "10.0.0.2", map[string]string{
			daosv1alpha1.AnnotationFabricIface: "ens2np0",
			daosv1alpha1.AnnotationBdevList:    "0000:03:00.0",
			daosv1alpha1.AnnotationBdevDSN:     "0000:03:00.0=DSN3"})
		mkNode(ctx, "n3", "10.0.0.3", nil) // no facts yet: must be reported, not rendered
		sys := &daosv1alpha1.DaosSystem{ObjectMeta: metav1.ObjectMeta{Name: sysName},
			Spec: daosv1alpha1.DaosSystemSpec{Version: "2.8.0", Namespace: "daos-test",
				Images:       daosv1alpha1.ImagesSpec{Server: "s", Agent: "a", Admin: "d"},
				NodeSelector: map[string]string{daosv1alpha1.LabelRole: "storage"},
				MsReplicas:   1, Provider: "ofi+verbs;ofi_rxm", NrHugepages: new(int32(8192)), AllowInsecure: true,
				Engines: []daosv1alpha1.EngineSpec{{Targets: 8, Helpers: new(int32(2)), ScmSizeGiB: 32}}}}
		Expect(k8sClient.Create(ctx, sys)).To(Succeed())
	})
	AfterEach(func() {
		sys := &daosv1alpha1.DaosSystem{}
		if err := k8sClient.Get(ctx, nn, sys); err == nil {
			Expect(k8sClient.Delete(ctx, sys)).To(Succeed())
		}
		for _, n := range []string{"n1", "n2", "n3"} {
			_ = k8sClient.Delete(ctx, &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: n}})
		}
		// envtest has no GC: remove ConfigMaps ourselves
		_ = k8sClient.Delete(ctx, &appsv1.DaemonSet{ObjectMeta: metav1.ObjectMeta{Namespace: "daos-test", Name: "t1-hostprep"}})
		_ = k8sClient.Delete(ctx, &appsv1.DaemonSet{ObjectMeta: metav1.ObjectMeta{Namespace: "daos-test", Name: "t1-agent"}})
		_ = k8sClient.Delete(ctx, &corev1.Service{ObjectMeta: metav1.ObjectMeta{Namespace: "daos-test", Name: "t1-metrics"}})
		_ = k8sClient.Delete(ctx, &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: "daos-test", Name: "t1-certs"}})
		stss := &appsv1.StatefulSetList{}
		_ = k8sClient.List(ctx, stss)
		for i := range stss.Items {
			if stss.Items[i].Namespace == "daos-test" {
				_ = k8sClient.Delete(ctx, &stss.Items[i])
			}
		}
		cms := &corev1.ConfigMapList{}
		_ = k8sClient.List(ctx, cms)
		for i := range cms.Items {
			if cms.Items[i].Namespace == "daos-test" {
				_ = k8sClient.Delete(ctx, &cms.Items[i])
			}
		}
	})

	reconcileOnce := func() {
		r := &DaosSystemReconciler{Client: k8sClient, Scheme: k8sClient.Scheme()}
		_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: nn})
		Expect(err).NotTo(HaveOccurred())
	}
	reconcileWith := func(f *fakeDmg) reconcile.Result {
		r := &DaosSystemReconciler{Client: k8sClient, Scheme: k8sClient.Scheme(), Dmg: f, DisableProbeHold: true}
		res, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: nn})
		Expect(err).NotTo(HaveOccurred())
		return res
	}
	getSys := func() *daosv1alpha1.DaosSystem {
		sys := &daosv1alpha1.DaosSystem{}
		Expect(k8sClient.Get(ctx, nn, sys)).To(Succeed())
		return sys
	}
	cond := func(sys *daosv1alpha1.DaosSystem, t string) *metav1.Condition {
		c := meta.FindStatusCondition(sys.Status.Conditions, t)
		Expect(c).NotTo(BeNil(), t)
		return c
	}
	// envtest runs no StatefulSet controller: fake the pods being Ready
	markServersReady := func(nodes ...string) {
		for _, n := range nodes {
			sts := &appsv1.StatefulSet{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: "daos-test", Name: "t1-server-" + n}, sts)).To(Succeed())
			sts.Status.Replicas, sts.Status.ReadyReplicas = 1, 1
			Expect(k8sClient.Status().Update(ctx, sts)).To(Succeed())
		}
	}
	approve := func() {
		sys := getSys()
		if sys.Annotations == nil {
			sys.Annotations = map[string]string{}
		}
		sys.Annotations[daosv1alpha1.AnnotationFormatApproved] = "true"
		Expect(k8sClient.Update(ctx, sys)).To(Succeed())
	}

	It("renders one server ConfigMap per node with facts and reports the node without facts", func() {
		reconcileOnce()
		sys := &daosv1alpha1.DaosSystem{}
		Expect(k8sClient.Get(ctx, nn, sys)).To(Succeed())
		Expect(sys.Status.SelectedNodes).To(Equal([]string{"n1", "n2", "n3"}))
		Expect(sys.Status.MsReplicaNodes).To(Equal([]string{"n1"}))
		Expect(meta.IsStatusConditionTrue(sys.Status.Conditions, daosv1alpha1.ConditionNodesSelected)).To(BeTrue())
		Expect(meta.IsStatusConditionFalse(sys.Status.Conditions, daosv1alpha1.ConditionDriveConflict)).To(BeTrue())
		Expect(meta.IsStatusConditionFalse(sys.Status.Conditions, daosv1alpha1.ConditionConfigRendered)).To(BeTrue(), "n3 has no facts -> Partial")

		cm := &corev1.ConfigMap{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: "daos-test", Name: "t1-server-n2"}, cm)).To(Succeed())
		yml := cm.Data["daos_server.yml"]
		Expect(yml).To(ContainSubstring("fabric_iface: ens2np0"))
		Expect(yml).To(ContainSubstring(`- "0000:03:00.0"`))
		Expect(yml).To(ContainSubstring("mgmt_svc_replicas:\n  - 10.0.0.1"))
		Expect(yml).NotTo(ContainSubstring("access_points"))
		Expect(cm.OwnerReferences).To(HaveLen(1))

		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: "daos-test", Name: "t1-agent"}, cm)).To(Succeed())
		Expect(cm.Data["daos_agent.yml"]).To(ContainSubstring("access_points:\n  - 10.0.0.1"))
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: "daos-test", Name: "t1-control"}, cm)).To(Succeed())
		Expect(strings.Count(cm.Data["daos_control.yml"], "\n  - 10.0.0.")).To(Equal(2), "hostlist = rendered nodes only")

		var n3 daosv1alpha1.NodeConfigStatus
		for _, nc := range sys.Status.NodeConfigs {
			if nc.Node == "n3" {
				n3 = nc
			}
		}
		Expect(n3.Ready).To(BeFalse())
		Expect(n3.Message).To(ContainSubstring(daosv1alpha1.AnnotationFabricIface))
		err := k8sClient.Get(ctx, types.NamespacedName{Namespace: "daos-test", Name: "t1-server-n3"}, &corev1.ConfigMap{})
		Expect(err).To(HaveOccurred(), "no ConfigMap for a node without facts")

		By("deploying the host-preparation DaemonSet with the system's node selector")
		ds := &appsv1.DaemonSet{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: "daos-test", Name: "t1-hostprep"}, ds)).To(Succeed())
		Expect(ds.Spec.Template.Spec.NodeSelector).To(HaveKeyWithValue(daosv1alpha1.LabelRole, "storage"))
		Expect(ds.Spec.Template.Spec.HostNetwork).To(BeTrue())
		Expect(*ds.Spec.Template.Spec.Containers[0].SecurityContext.Privileged).To(BeTrue())
		Expect(ds.Spec.Template.Spec.Containers[0].Env).To(ContainElement(corev1.EnvVar{Name: "DAOS_HOSTPREP_BIND_NVME", Value: "false"}), "discover-only by default")
		Expect(ds.Spec.Template.Spec.Containers[0].VolumeMounts).To(ContainElement(corev1.VolumeMount{Name: "modules", MountPath: "/lib/modules", ReadOnly: true}),
			"nvme prepare runs SPDK setup.sh, which modprobes the user-space driver")
		Expect(ds.Spec.Template.Spec.Volumes).To(ContainElement(HaveField("Name", "modules")))
		Expect(ds.OwnerReferences).To(HaveLen(1))
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: "daos-test", Name: "daos-hostprep"}, &corev1.ServiceAccount{})).To(Succeed())
	})

	It("gives every pod it creates spec.imagePullSecrets, for images in a private registry", func() {
		sys := getSys()
		sys.Spec.ImagePullSecrets = []corev1.LocalObjectReference{{Name: "regcred"}}
		Expect(k8sClient.Update(ctx, sys)).To(Succeed())
		f := &fakeDmg{script: map[string]*dmg.Result{}}
		reconcileWith(f)
		want := []corev1.LocalObjectReference{{Name: "regcred"}}
		ds := &appsv1.DaemonSet{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: "daos-test", Name: "t1-hostprep"}, ds)).To(Succeed())
		Expect(ds.Spec.Template.Spec.ImagePullSecrets).To(Equal(want), "hostprep")
		sts := &appsv1.StatefulSet{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: "daos-test", Name: "t1-server-n1"}, sts)).To(Succeed())
		Expect(sts.Spec.Template.Spec.ImagePullSecrets).To(Equal(want), "server")
		Expect(f.last("-dmg-query")).NotTo(BeNil())
		Expect(f.last("-dmg-query").ImagePullSecrets).To(Equal(want), "dmg Jobs")
	})

	It("checks the bdev layout of a formatted control_metadata before daos_server starts (#38)", func() {
		reconcileOnce()
		sts := &appsv1.StatefulSet{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: "daos-test", Name: "t1-server-n1"}, sts)).To(Succeed())
		ic := sts.Spec.Template.Spec.InitContainers
		Expect(ic).To(HaveLen(1))
		Expect(ic[0].Name).To(Equal(bdevLayoutContainer))
		Expect(ic[0].Image).To(Equal(hostPrepImage(getSys())))
		Expect(ic[0].Args).To(Equal([]string{"-check-bdev-layout", "0=nvme:0000:03:00.0,0000:04:00.0", "-control-metadata", "/var/daos/control_metadata"}))
		Expect(ic[0].VolumeMounts).To(Equal([]corev1.VolumeMount{{Name: "data", MountPath: "/var/daos", ReadOnly: true}}))
	})

	It("tells a file-class engine without bdevList to list file paths, not to wait for node facts (#16)", func() {
		sys := getSys()
		sys.Spec.Engines[0].BdevClass, sys.Spec.Engines[0].FabricIface = "file", "ens2"
		Expect(k8sClient.Update(ctx, sys)).To(Succeed())
		reconcileOnce()
		var n3 daosv1alpha1.NodeConfigStatus
		for _, nc := range getSys().Status.NodeConfigs {
			if nc.Node == "n3" {
				n3 = nc
			}
		}
		Expect(n3.Message).To(ContainSubstring("bdevClass file needs file paths"))
		Expect(n3.Message).To(ContainSubstring("spec.engines[0].bdevList"))
		Expect(n3.Message).NotTo(HavePrefix("waiting for node facts"))
	})

	Context("with more than one engine per node", func() {
		// what a server pod of n1 runs with: its daos_server.yml and its pod template
		n1Runs := func() (string, string, string) {
			cm, sts := &corev1.ConfigMap{}, &appsv1.StatefulSet{}
			key := types.NamespacedName{Namespace: "daos-test", Name: "t1-server-n1"}
			Expect(k8sClient.Get(ctx, key, cm)).To(Succeed())
			Expect(k8sClient.Get(ctx, key, sts)).To(Succeed())
			return cm.Data[keyServerYML], cm.ResourceVersion, sts.Spec.Template.String()
		}
		messageOf := func(node string) string {
			for _, nc := range getSys().Status.NodeConfigs {
				if nc.Node == node {
					return nc.Message
				}
			}
			return ""
		}

		It("refuses engines that each discover every device, before any pod starts", func() {
			sys := getSys()
			sys.Spec.Engines = append(sys.Spec.Engines, *sys.Spec.Engines[0].DeepCopy())
			Expect(k8sClient.Update(ctx, sys)).To(Succeed())
			reconcileOnce()
			Expect(cond(getSys(), daosv1alpha1.ConditionConfigRendered).Status).To(Equal(metav1.ConditionFalse))
			Expect(messageOf("n1")).To(ContainSubstring("engines 0 and 1 both get device 0000:03:00.0"))
			Expect(messageOf("n1")).To(ContainSubstring("bdevList"))
			for _, n := range []string{"n1", "n2"} {
				err := k8sClient.Get(ctx, types.NamespacedName{Namespace: "daos-test", Name: "t1-server-" + n}, &appsv1.StatefulSet{})
				Expect(apierrors.IsNotFound(err)).To(BeTrue(), "no server workload on "+n)
			}
		})

		It("leaves a running system's devices as they are", func() {
			By("one engine on discovered devices")
			reconcileOnce()
			yml, rev, tmpl := n1Runs()
			Expect(yml).To(ContainSubstring("0000:03:00.0"))
			Expect(yml).To(ContainSubstring("0000:04:00.0"))

			By("a second engine without its own list is refused: the running config and pod template stay")
			sys := getSys()
			sys.Spec.Engines = append(sys.Spec.Engines, *sys.Spec.Engines[0].DeepCopy())
			Expect(k8sClient.Update(ctx, sys)).To(Succeed())
			reconcileOnce()
			Expect(messageOf("n1")).To(ContainSubstring("both get device"))
			yml2, rev2, tmpl2 := n1Runs()
			Expect(yml2).To(Equal(yml))
			Expect(rev2).To(Equal(rev))
			Expect(tmpl2).To(Equal(tmpl))
		})

		It("gives each engine exactly the devices its own list names, on every reconcile", func() {
			sys := getSys()
			sys.Spec.Engines = append(sys.Spec.Engines, *sys.Spec.Engines[0].DeepCopy())
			sys.Spec.Engines[0].BdevList, sys.Spec.Engines[1].BdevList = []string{"0000:04:00.0"}, []string{"0000:03:00.0"}
			Expect(k8sClient.Update(ctx, sys)).To(Succeed())
			reconcileOnce()
			yml, rev, _ := n1Runs()
			Expect(strings.Count(yml, "0000:03:00.0")).To(Equal(1))
			Expect(strings.Count(yml, "0000:04:00.0")).To(Equal(1))
			Expect(strings.Index(yml, "0000:04:00.0")).To(BeNumerically("<", strings.Index(yml, "0000:03:00.0")), "engine 0 keeps the device its list names")
			reconcileOnce()
			_, rev2, _ := n1Runs()
			Expect(rev2).To(Equal(rev))
		})
	})

	It("reports engines that are down while their server pods are Ready (#37)", func() {
		f := &fakeDmg{script: map[string]*dmg.Result{"system query -v": {Done: true, Output: dmgMembers}}}
		reconcileWith(f)
		markServersReady("n1", "n2")
		reconcileWith(f)
		sys := getSys()
		Expect(cond(sys, daosv1alpha1.ConditionEnginesReady).Status).To(Equal(metav1.ConditionTrue))
		Expect(cond(sys, daosv1alpha1.ConditionEnginesReady).Message).To(Equal("2/2 engine(s) joined on 2 node(s)"))

		By("the engine on n2 died: its pod stays Ready, EnginesReady says which node and where to look")
		f.set("system query -v", &dmg.Result{Done: true, Output: `{"response": {"members": [
		  {"addr": "10.0.0.1:10001", "state": "joined", "rank": 0, "uuid": "u0", "fault_domain": "/n1"},
		  {"addr": "10.0.0.2:10001", "state": "errored", "rank": 1, "uuid": "u1", "fault_domain": "/n2"}]}, "error": null, "status": 0}`})
		reconcileWith(f)
		sys = getSys()
		Expect(cond(sys, daosv1alpha1.ConditionServersReady).Status).To(Equal(metav1.ConditionTrue), "pods are still Ready")
		c := cond(sys, daosv1alpha1.ConditionEnginesReady)
		Expect(c.Status).To(Equal(metav1.ConditionFalse))
		Expect(c.Reason).To(Equal("EnginesDown"))
		Expect(c.Message).To(HavePrefix("n2: 0/1 engine(s) joined (rank 1 errored)"))
		Expect(c.Message).NotTo(ContainSubstring("n1:"))
		Expect(c.Message).To(And(ContainSubstring("/var/log/daos/daos_engine"), ContainSubstring("DER_NOMEM")))
		Expect(cond(sys, daosv1alpha1.ConditionReady).Message).To(ContainSubstring("see condition EnginesReady"))

		By("no rank registered for a node at all")
		f.set("system query -v", &dmg.Result{Done: true, Output: `{"response": {"members": [
		  {"addr": "10.0.0.1:10001", "state": "joined", "rank": 0, "uuid": "u0", "fault_domain": "/n1"}]}, "error": null, "status": 0}`})
		reconcileWith(f)
		Expect(cond(getSys(), daosv1alpha1.ConditionEnginesReady).Message).To(HavePrefix("n2: 0/1 engine(s) joined (no rank registered: not formatted yet, or the engine died before joining)"))
	})

	It("marks ranks of a down node unresponsive when dmg system query does not answer", func() {
		timedOut := fmt.Sprintf(`{"response":null,"error":"%s 60 s","status":-1}`, dmg.TimeoutError)
		leaderDown := `{"response": {"current_leader": "10.0.0.1:10001",
		  "replicas": ["10.0.0.1:10001", "10.0.0.2:10001"], "down_replicas": ["10.0.0.2:10001"]}, "error": null, "status": 0}`
		f := &fakeDmg{script: map[string]*dmg.Result{"system query -v": {Done: true, Output: dmgMembers + "\n" + dmgLeaderOK}}}
		reconcileWith(f)
		markServersReady("n1", "n2")
		reconcileWith(f)
		Expect(f.last("-dmg-query").FirstTimeoutSeconds).To(Equal(membershipQueryTimeout))
		before := getSys().Status.LastQueryTime
		Expect(before).NotTo(BeNil())

		By("n2 powers off: its server pod goes NotReady and the query times out")
		sts := &appsv1.StatefulSet{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: "daos-test", Name: "t1-server-n2"}, sts)).To(Succeed())
		sts.Status.ReadyReplicas = 0
		Expect(k8sClient.Status().Update(ctx, sts)).To(Succeed())
		f.set("system query -v", &dmg.Result{Done: true, Output: timedOut + "\n" + leaderDown})
		reconcileWith(f)
		sys := getSys()
		Expect(sys.Status.Ranks).To(Equal([]daosv1alpha1.RankStatus{{Rank: 0, Node: "n1", State: "joined"}, {Rank: 1, Node: "n2", State: "unresponsive"}}))
		Expect(sys.Status.RanksJoined).To(Equal(int32(1)))
		Expect(sys.Status.LastQueryTime.Time.Equal(before.Time)).To(BeTrue(), "the membership answer is not refreshed")
		c := cond(sys, daosv1alpha1.ConditionFormatted)
		Expect(c.Reason).To(Equal("MembershipStale"))
		Expect(c.Message).To(ContainSubstring("rank 1 (n2)"))

		By("the query answers again: dmg's view replaces the inferred state")
		markServersReady("n2")
		f.set("system query -v", &dmg.Result{Done: true, Output: dmgMembers + "\n" + dmgLeaderOK})
		reconcileWith(f)
		sys = getSys()
		Expect(sys.Status.RanksJoined).To(Equal(int32(2)))
		Expect(cond(sys, daosv1alpha1.ConditionFormatted).Reason).NotTo(Equal("MembershipStale"))
	})

	It("does not call a system Ready whose management service lists ranks on nodes without a server (#38)", func() {
		f := &fakeDmg{script: map[string]*dmg.Result{"system query -v": {Done: true, Output: `{"response": {"members": [
		  {"addr": "10.0.0.1:10001", "state": "joined", "rank": 0, "uuid": "u0", "fault_domain": "/n1"},
		  {"addr": "10.0.0.2:10001", "state": "joined", "rank": 1, "uuid": "u1", "fault_domain": "/n2"},
		  {"addr": "10.0.0.9:10001", "state": "joined", "rank": 2, "uuid": "u2", "fault_domain": "/gone"}]}, "error": null, "status": 0}`}}}
		reconcileWith(f)
		markServersReady("n1", "n2")
		reconcileWith(f)
		sys := getSys()
		c := cond(sys, daosv1alpha1.ConditionEnginesReady)
		Expect(c.Status).To(Equal(metav1.ConditionFalse))
		Expect(c.Reason).To(Equal("StaleMembers"))
		Expect(c.Message).To(HavePrefix("rank 2 at 10.0.0.9 (joined): the management service lists these ranks but no server pod"))
		Expect(c.Message).To(ContainSubstring("/var/daos/<system>"))
		r := cond(sys, daosv1alpha1.ConditionReady)
		Expect(r.Status).To(Equal(metav1.ConditionFalse))
		Expect(r.Reason).To(Equal("StaleMembers"))

		By("once the member list matches the server nodes the system is Ready again")
		f.set("system query -v", &dmg.Result{Done: true, Output: dmgMembers})
		reconcileWith(f)
		Expect(cond(getSys(), daosv1alpha1.ConditionEnginesReady).Reason).To(Equal("AllJoined"))
		Expect(cond(getSys(), daosv1alpha1.ConditionReady).Status).To(Equal(metav1.ConditionTrue))
	})

	It("does not wait for ranks an administrator excluded on a node without a server", func() {
		// DAOS 2.8 cannot remove a member: a node taken out for good (exclude, then the
		// label and the workload removed) leaves its ranks AdminExcluded in the list
		f := &fakeDmg{script: map[string]*dmg.Result{"system query -v": {Done: true, Output: `{"response": {"members": [
		  {"addr": "10.0.0.1:10001", "state": "joined", "rank": 0, "uuid": "u0", "fault_domain": "/n1"},
		  {"addr": "10.0.0.2:10001", "state": "joined", "rank": 1, "uuid": "u1", "fault_domain": "/n2"},
		  {"addr": "10.0.0.9:10001", "state": "adminexcluded", "rank": 2, "uuid": "u2", "fault_domain": "/gone"}]}, "error": null, "status": 0}`}}}
		reconcileWith(f)
		markServersReady("n1", "n2")
		reconcileWith(f)
		sys := getSys()
		c := cond(sys, daosv1alpha1.ConditionEnginesReady)
		Expect(c.Status).To(Equal(metav1.ConditionTrue))
		Expect(c.Reason).To(Equal("AllJoined"))
		Expect(c.Message).To(ContainSubstring("excluded by an administrator on a node without a server pod: rank 2 at 10.0.0.9"))
		Expect(sys.Status.RanksTotal).To(Equal(int32(3)), "status still mirrors dmg")
		r := cond(sys, daosv1alpha1.ConditionReady)
		Expect(r.Status).To(Equal(metav1.ConditionTrue))
		Expect(r.Message).To(Equal("2 ranks joined"))

		By("a rank excluded on a node that still runs a server is still waited for")
		f.set("system query -v", &dmg.Result{Done: true, Output: `{"response": {"members": [
		  {"addr": "10.0.0.1:10001", "state": "joined", "rank": 0, "uuid": "u0", "fault_domain": "/n1"},
		  {"addr": "10.0.0.2:10001", "state": "adminexcluded", "rank": 1, "uuid": "u1", "fault_domain": "/n2"}]}, "error": null, "status": 0}`})
		reconcileWith(f)
		sys = getSys()
		Expect(cond(sys, daosv1alpha1.ConditionEnginesReady).Reason).To(Equal("EnginesDown"))
		Expect(cond(sys, daosv1alpha1.ConditionReady).Status).To(Equal(metav1.ConditionFalse))

		By("the node's address changes while it is served: the workload keeps the old one too")
		// the StatefulSet updates OnDelete, so the engine is still registered as 10.0.0.2
		n2 := &corev1.Node{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: "n2"}, n2)).To(Succeed())
		if n2.Annotations == nil {
			n2.Annotations = map[string]string{}
		}
		n2.Annotations[daosv1alpha1.AnnotationControlAddr] = "10.0.0.22"
		Expect(k8sClient.Update(ctx, n2)).To(Succeed())
		reconcileWith(f)
		sts := &appsv1.StatefulSet{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: "daos-test", Name: "t1-server-n2"}, sts)).To(Succeed())
		Expect(sts.Annotations).To(HaveKeyWithValue(annServerControlAddr, "10.0.0.2,10.0.0.22"))

		By("the node leaves the selector but its server workload is still there: the removal is not finished")
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: "n2"}, n2)).To(Succeed())
		delete(n2.Labels, daosv1alpha1.LabelRole)
		Expect(k8sClient.Update(ctx, n2)).To(Succeed())
		reconcileWith(f)
		sys = getSys()
		c = cond(sys, daosv1alpha1.ConditionEnginesReady)
		Expect(c.Status).To(Equal(metav1.ConditionFalse))
		Expect(c.Reason).To(Equal("ExcludedServerRemains"))
		Expect(c.Message).To(HavePrefix("rank 1 at 10.0.0.2 (StatefulSet t1-server-n2)"))
		Expect(cond(sys, daosv1alpha1.ConditionReady).Status).To(Equal(metav1.ConditionFalse))

		By("the Node object goes first: the address the workload recorded still ties its rank to it")
		// a rank is known by its address only; rank 2 on another node gone for good stays retired
		f.set("system query -v", &dmg.Result{Done: true, Output: `{"response": {"members": [
		  {"addr": "10.0.0.1:10001", "state": "joined", "rank": 0, "uuid": "u0", "fault_domain": "/n1"},
		  {"addr": "10.0.0.2:10001", "state": "adminexcluded", "rank": 1, "uuid": "u1", "fault_domain": "/n2"},
		  {"addr": "10.0.0.9:10001", "state": "adminexcluded", "rank": 2, "uuid": "u2", "fault_domain": "/gone"}]}, "error": null, "status": 0}`})
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: "daos-test", Name: "t1-server-n2"}, sts)).To(Succeed())
		Expect(sts.Annotations).To(HaveKeyWithValue(annServerControlAddr, "10.0.0.2,10.0.0.22"))
		Expect(k8sClient.Delete(ctx, n2)).To(Succeed())
		reconcileWith(f)
		sys = getSys()
		c = cond(sys, daosv1alpha1.ConditionEnginesReady)
		Expect(c.Reason).To(Equal("ExcludedServerRemains"))
		Expect(c.Message).To(HavePrefix("rank 1 at 10.0.0.2 (StatefulSet t1-server-n2):"))
		Expect(c.Message).NotTo(ContainSubstring("rank 2"), "a retired rank elsewhere is not tied to this workload")
		Expect(cond(sys, daosv1alpha1.ConditionReady).Status).To(Equal(metav1.ConditionFalse))

		By("a workload from before the address record: no excluded rank can be told apart from its own")
		delete(sts.Annotations, annServerControlAddr)
		Expect(k8sClient.Update(ctx, sts)).To(Succeed())
		reconcileWith(f)
		c = cond(getSys(), daosv1alpha1.ConditionEnginesReady)
		Expect(c.Reason).To(Equal("ExcludedServerRemains"))
		Expect(c.Message).To(ContainSubstring("rank 1 at 10.0.0.2 (perhaps StatefulSet t1-server-n2, whose Node is deleted and which records no address)"))
		Expect(rankRetired(map[string]bool{}, map[string]string{leftoverUnresolved: "t1-server-n2"}, "10.0.0.9", memberAdminExcluded)).
			To(BeFalse(), "the upgrade's Verifying uses the same rule")
		Expect(rankRetired(map[string]bool{}, map[string]string{"10.0.0.2": "t1-server-n2"}, "10.0.0.9", memberAdminExcluded)).
			To(BeTrue(), "a workload whose address is known holds back its own ranks only")
		Expect(recordAddr(map[string]string{annServerControlAddr: "10.0.0.2"}, "10.0.0.2")).To(Equal("10.0.0.2"))
		long := map[string]string{annServerControlAddr: "a1,a2,a3,a4,a5,a6,a7,a8"}
		Expect(recordAddr(long, "a9")).To(Equal("a2,a3,a4,a5,a6,a7,a8,a9"), "the oldest address drops off")

		By("with the workload deleted the rank is retired and the rest decides")
		Expect(k8sClient.Delete(ctx, &appsv1.StatefulSet{ObjectMeta: metav1.ObjectMeta{Namespace: "daos-test", Name: "t1-server-n2"}})).To(Succeed())
		reconcileWith(f)
		sys = getSys()
		Expect(cond(sys, daosv1alpha1.ConditionEnginesReady).Reason).To(Equal("AllJoined"))
		r = cond(sys, daosv1alpha1.ConditionReady)
		Expect(r.Status).To(Equal(metav1.ConditionTrue))
		Expect(r.Message).To(Equal("1 ranks joined"))
	})

	It("needs only Job nodes for an external system", func() {
		f := &fakeDmg{script: map[string]*dmg.Result{"system query -v": {Done: true, Output: dmgMembers}}}
		sys := getSys()
		sys.Spec.ExternalMsReplicas = []string{"10.9.9.1"}
		sys.Spec.MsReplicas = 3
		sys.Spec.NodeSelector = map[string]string{daosv1alpha1.LabelRole: "no-such-node"}
		Expect(k8sClient.Update(ctx, sys)).To(Succeed())
		reconcileWith(f)
		c := cond(getSys(), daosv1alpha1.ConditionNodesSelected)
		Expect(c.Reason).To(Equal("InsufficientNodes"))
		Expect(c.Message).To(ContainSubstring("spec.jobNodeSelector"))

		sys = getSys()
		sys.Spec.JobNodeSelector = map[string]string{daosv1alpha1.LabelRole: "storage"}
		Expect(k8sClient.Update(ctx, sys)).To(Succeed())
		reconcileWith(f)
		sys = getSys()
		Expect(cond(sys, daosv1alpha1.ConditionNodesSelected).Status).To(Equal(metav1.ConditionTrue))
		Expect(f.last("-dmg-query").NodeSelector).To(Equal(map[string]string{daosv1alpha1.LabelRole: "storage"}))
		Expect(cond(sys, daosv1alpha1.ConditionReady).Status).To(Equal(metav1.ConditionTrue))
	})

	It("runs the dmg Jobs on spec.jobNodeSelector when it is set", func() {
		sys := &daosv1alpha1.DaosSystem{Spec: daosv1alpha1.DaosSystemSpec{NodeSelector: map[string]string{"role": "storage"}}}
		Expect(jobNodeSelector(sys)).To(Equal(map[string]string{"role": "storage"}))
		sys.Spec.JobNodeSelector = map[string]string{"kubernetes.io/hostname": "n1"}
		Expect(jobNodeSelector(sys)).To(Equal(map[string]string{"kubernetes.io/hostname": "n1"}))
	})

	It("starts an engine that died under a Ready server pod, a bounded number of times (§13 #24)", func() {
		resetEngineRestarts()
		savedGrace, savedInterval := engineRestartGrace, engineRestartInterval
		DeferCleanup(func() { engineRestartGrace, engineRestartInterval = savedGrace, savedInterval; resetEngineRestarts() })
		members := func(state1 string) *dmg.Result {
			return &dmg.Result{Done: true, Output: fmt.Sprintf(`{"response": {"members": [
			  {"addr": "10.0.0.1:10001", "state": "joined", "rank": 0, "uuid": "u0", "fault_domain": "/n1"},
			  {"addr": "10.0.0.2:10001", "state": %q, "rank": 1, "uuid": "u1", "fault_domain": "/n2"}]}, "error": null, "status": 0}`, state1)}
		}
		const start = "system start --ranks=1"
		f := &fakeDmg{script: map[string]*dmg.Result{"system query -v": members("joined"),
			start: {Done: true, Output: `{"response": {"Results": [{"Rank": 1, "Errored": false, "Msg": "", "state": "ready"}]}, "error": null, "status": 0}`}}}
		reconcileWith(f)
		markServersReady("n1", "n2")
		reconcileWith(f)

		By("inside the grace period nothing is started: the engine may still be coming up")
		f.set("system query -v", members("errored"))
		reconcileWith(f)
		Expect(f.count(start)).To(BeZero())

		By("past the grace period dmg system start runs for that rank only")
		engineRestartGrace, engineRestartInterval = 0, time.Hour
		reconcileWith(f)
		Expect(f.count(start)).To(Equal(1))
		Expect(cond(getSys(), daosv1alpha1.ConditionEnginesReady).Message).To(ContainSubstring("engine start requested by the operator: rank 1 1/3"))
		reconcileWith(f)
		Expect(f.count(start)).To(Equal(1), "not again inside the interval")

		By("after engineRestartMax starts the operator stops trying")
		engineRestartInterval = 0
		for range 4 {
			reconcileWith(f)
		}
		Expect(f.count(start)).To(Equal(engineRestartMax))

		By("a rank that joined starts over; a stopped or admin-excluded rank is never started")
		f.set("system query -v", members("joined"))
		reconcileWith(f)
		for _, st := range []string{"stopped", "adminexcluded"} {
			f.set("system query -v", members(st))
			reconcileWith(f)
			reconcileWith(f)
		}
		Expect(f.count(start)).To(Equal(engineRestartMax))

		By("nothing is started while a human rank operation is requested")
		f.set("system query -v", members("excluded"))
		sys := getSys()
		sys.Annotations = map[string]string{daosv1alpha1.AnnotationRankOp: "reintegrate:1"}
		Expect(k8sClient.Update(ctx, sys)).To(Succeed())
		reconcileWith(f) // the rank op job is created and still running
		Expect(f.count(start)).To(Equal(engineRestartMax))

		By("the excluded rank is started once the request is gone")
		sys = getSys()
		delete(sys.Annotations, daosv1alpha1.AnnotationRankOp)
		Expect(k8sClient.Update(ctx, sys)).To(Succeed())
		reconcileWith(f)
		Expect(f.count(start)).To(Equal(engineRestartMax + 1))
	})

	It("stops and starts an excluded engine that a start left excluded, and keeps trying after an outage", func() {
		resetEngineRestarts()
		savedGrace, savedInterval, savedSlow := engineRestartGrace, engineRestartInterval, engineRestartSlowInterval
		DeferCleanup(func() {
			engineRestartGrace, engineRestartInterval, engineRestartSlowInterval = savedGrace, savedInterval, savedSlow
			resetEngineRestarts()
		})
		members := func(state1 string) *dmg.Result {
			return &dmg.Result{Done: true, Output: fmt.Sprintf(`{"response": {"members": [
			  {"addr": "10.0.0.1:10001", "state": "joined", "rank": 0, "uuid": "u0", "fault_domain": "/n1"},
			  {"addr": "10.0.0.2:10001", "state": %q, "rank": 1, "uuid": "u1", "fault_domain": "/n2"}]}, "error": null, "status": 0}`, state1)}
		}
		const start, stop = "system start --ranks=1", "system stop --force --ranks=1"
		accepted := &dmg.Result{Done: true, Output: `{"response": {"Results": [{"Rank": 1, "Errored": false, "Msg": "", "state": "excluded"}]}, "error": null, "status": 0}`}
		refused := &dmg.Result{Done: true, ExitCode: 1, Output: `{"response": null, "error": "system start failed: rpc error: code = Unavailable desc = connection error: dial tcp 10.0.0.1:10001: connect: connection refused", "status": -1}`}
		bounced := &dmg.Result{Done: true, Output: `{"response": {"Results": [{"Rank": 1, "Errored": false, "Msg": "", "state": "stopped"}]}, "error": null, "status": 0}
{"response": {"Results": [{"Rank": 1, "Errored": false, "Msg": "", "state": "ready"}]}, "error": null, "status": 0}`}
		f := &fakeDmg{script: map[string]*dmg.Result{"system query -v": members("joined"), start: refused, stop: bounced}}
		reconcileWith(f)
		markServersReady("n1", "n2")
		reconcileWith(f)
		engineRestartGrace, engineRestartInterval, engineRestartSlowInterval = 0, 0, time.Hour
		f.set("system query -v", members("excluded"))

		By("a start the management service never received is not an attempt")
		for range engineRestartMax + 2 {
			reconcileWith(f)
		}
		Expect(f.count(start)).To(Equal(engineRestartMax + 2))
		Expect(f.count(stop)).To(BeZero(), "DAOS never answered, so nothing says the engine is running")

		By("a start DAOS accepted that left the rank excluded: the next attempt stops the engine first")
		f.set(start, accepted)
		reconcileWith(f)
		Expect(f.count(start)).To(Equal(engineRestartMax + 3))
		Expect(f.count(stop)).To(BeZero())
		reconcileWith(f)
		Expect(f.count(stop)).To(Equal(1))
		b := f.last(jobEngineBounceSuffix)
		Expect(b.Args).To(Equal([]string{"system", "stop", "--force", "--ranks=1"}))
		Expect(b.Then).To(Equal([]string{"system", "start", "--ranks=1"}))

		By("an errored rank is only started, never stopped: its engine is already dead")
		resetEngineRestarts()
		f.set("system query -v", members("errored"))
		reconcileWith(f)
		reconcileWith(f)
		Expect(f.count(stop)).To(Equal(1))

		By("after engineRestartMax attempts it says so and tries again every engineRestartSlowInterval")
		for range 4 {
			reconcileWith(f)
		}
		Expect(f.count(start)).To(Equal(engineRestartMax + 3 + engineRestartMax))
		engineRestartSlowInterval = 0
		reconcileWith(f)
		Expect(f.count(start)).To(Equal(engineRestartMax + 3 + engineRestartMax + 1))
	})

	It("starts a rank it stopped itself when the start after the stop did not come through", func() {
		resetEngineRestarts()
		savedGrace, savedInterval, savedSlow := engineRestartGrace, engineRestartInterval, engineRestartSlowInterval
		DeferCleanup(func() {
			engineRestartGrace, engineRestartInterval, engineRestartSlowInterval = savedGrace, savedInterval, savedSlow
			resetEngineRestarts()
		})
		members := func(state1 string) *dmg.Result {
			return &dmg.Result{Done: true, Output: fmt.Sprintf(`{"response": {"members": [
			  {"addr": "10.0.0.1:10001", "state": "joined", "rank": 0, "uuid": "u0", "fault_domain": "/n1"},
			  {"addr": "10.0.0.2:10001", "state": %q, "rank": 1, "uuid": "u1", "fault_domain": "/n2"}]}, "error": null, "status": 0}`, state1)}
		}
		const start, stop = "system start --ranks=1", "system stop --force --ranks=1"
		accepted := &dmg.Result{Done: true, Output: `{"response": {"Results": [{"Rank": 1, "Errored": false, "Msg": ""}]}, "error": null, "status": 0}`}
		stoppedOnly := &dmg.Result{Done: true, Output: `{"response": {"Results": [{"Rank": 1, "Errored": false, "Msg": ""}]}, "error": null, "status": 0}
{"response": null, "error": "unable to contact the DAOS Management Service", "status": -1}`}
		f := &fakeDmg{script: map[string]*dmg.Result{"system query -v": members("joined"), start: accepted, stop: stoppedOnly}}
		reconcileWith(f)
		markServersReady("n1", "n2")
		reconcileWith(f)
		engineRestartGrace, engineRestartInterval, engineRestartSlowInterval = 0, 0, time.Hour
		f.set("system query -v", members("excluded"))
		reconcileWith(f) // start, accepted; still excluded
		reconcileWith(f) // stop, then a start that never arrived
		Expect(f.count(stop)).To(Equal(1))
		Expect(f.count(start)).To(Equal(1))

		By("the rank is stopped now -- by the operator, so it is started")
		f.set("system query -v", members("stopped"))
		reconcileWith(f)
		Expect(f.count(start)).To(Equal(2))

		By("a rank stopped by someone else is left alone")
		resetEngineRestarts()
		reconcileWith(f)
		reconcileWith(f)
		Expect(f.count(start)).To(Equal(2))
	})

	It("restarts only the server pods of ranks whose start failed, not of ranks started in the same Job", func() {
		resetEngineRestarts()
		savedGrace, savedInterval := engineRestartGrace, engineRestartInterval
		DeferCleanup(func() { engineRestartGrace, engineRestartInterval = savedGrace, savedInterval; resetEngineRestarts() })
		engineRestartGrace, engineRestartInterval = 0, time.Hour
		p := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: "daos-test", Name: "t1-server-n2-0", Labels: map[string]string{
			daosv1alpha1.LabelSystem: sysName, daosv1alpha1.LabelRole: "server", daosv1alpha1.LabelNode: "n2"}},
			Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: serverContainer, Image: "s"}}}}
		const start = "system start --ranks=1,2"
		f := &fakeDmg{script: map[string]*dmg.Result{"system query -v": {Done: true, Output: dmgMembers},
			start: {Done: true, Output: `{"response": {"Results": [{"Rank": 1, "Errored": true, "Msg": "failed"}, {"Rank": 2, "Errored": false, "Msg": ""}]}, "error": null, "status": 0}`}}}
		reconcileWith(f)
		markServersReady("n1", "n2")
		reconcileWith(f)
		Expect(k8sClient.Create(ctx, p)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, p, client.GracePeriodSeconds(0)) })
		f.set("system query -v", &dmg.Result{Done: true, Output: `{"response": {"members": [
		  {"addr": "10.0.0.1:10001", "state": "joined", "rank": 0, "uuid": "u0", "fault_domain": "/n1"},
		  {"addr": "10.0.0.2:10001", "state": "errored", "rank": 1, "uuid": "u1", "fault_domain": "/n2"},
		  {"addr": "10.0.0.2:10001", "state": "errored", "rank": 2, "uuid": "u2", "fault_domain": "/n2"}]}, "error": null, "status": 0}`})
		reconcileWith(f)
		Expect(f.count(start)).To(Equal(1))
		got := &corev1.Pod{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: "daos-test", Name: "t1-server-n2-0"}, got)).To(Succeed())
		Expect(got.DeletionTimestamp.IsZero()).To(BeTrue(), "rank 2 on the node started without an error")
	})

	It("reads a stop-then-start Job by the start's answer", func() {
		job := engineRestartJob{ranks: "4,5", bounce: true}
		out := engineStartOutcome(&dmg.Result{Done: true, Output: `{"response": null, "error": "stop failed: something", "status": -1}
{"response": {"Results": [{"Rank": 4, "Errored": false, "Msg": ""}, {"Rank": 5, "Errored": false, "Msg": ""}]}, "error": null, "status": 0}`}, job)
		Expect(out.ok).To(BeTrue())
		Expect(out.msg).To(ContainSubstring("stop: stop failed: something"))
		Expect(out.msg).To(ContainSubstring("2 rank result(s), no errors"))
		out = engineStartOutcome(&dmg.Result{Done: true, Output: `{"response": null, "error": null, "status": 0}`}, job)
		Expect(out.ok).To(BeFalse(), "the start printed nothing")
		out = engineStartOutcome(&dmg.Result{Done: true, Output: `{"response": null, "error": "unable to contact the DAOS Management Service", "status": -1}`},
			engineRestartJob{ranks: "4"})
		Expect(out.unreachable).To(BeTrue())
		Expect(out.ok).To(BeFalse())
		out = engineStartOutcome(&dmg.Result{Done: true, Output: `{"response": {"Results": [{"Rank": 4, "Errored": true, "Msg": "x"}, {"Rank": 5, "Errored": false, "Msg": ""}]}, "error": null, "status": 0}`},
			engineRestartJob{ranks: "4,5"})
		Expect(out.stuck).To(Equal("4"), "only the rank that failed")
		out = engineStartOutcome(&dmg.Result{Done: true, Output: `{"response": {"Results": [{"Rank": 4, "Errored": true, "Msg": "x"}, {"Rank": 5, "Errored": false, "Msg": ""}]}, "error": null, "status": 0}
{"response": null, "error": "unable to contact the DAOS Management Service", "status": -1}`}, engineRestartJob{ranks: "4,5", bounce: true})
		Expect(out.stopped).To(Equal(map[int32]bool{5: true}), "only a rank the stop reported stopped is the operator's")
		out = engineStartOutcome(&dmg.Result{Done: true, Output: `{"response": null, "error": "stop failed", "status": -1}
{"response": null, "error": "unable to contact the DAOS Management Service", "status": -1}`}, engineRestartJob{ranks: "4", bounce: true})
		Expect(out.stopped).To(BeEmpty())
	})

	It("restarts the server pod when daos_server cannot start the engine, never one with a joined rank (§13 #24)", func() {
		resetEngineRestarts()
		savedGrace, savedInterval := engineRestartGrace, engineRestartInterval
		DeferCleanup(func() { engineRestartGrace, engineRestartInterval = savedGrace, savedInterval; resetEngineRestarts() })
		engineRestartGrace, engineRestartInterval = 0, time.Hour
		mkPod := func() *corev1.Pod {
			p := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: "daos-test", Name: "t1-server-n2-0", Labels: map[string]string{
				daosv1alpha1.LabelSystem: sysName, daosv1alpha1.LabelRole: "server", daosv1alpha1.LabelNode: "n2"}},
				Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: serverContainer, Image: "s"}}}}
			Expect(k8sClient.Create(ctx, p)).To(Succeed())
			DeferCleanup(func() { _ = k8sClient.Delete(ctx, p, client.GracePeriodSeconds(0)) })
			return p
		}
		podGone := func() bool {
			p := &corev1.Pod{}
			err := k8sClient.Get(ctx, types.NamespacedName{Namespace: "daos-test", Name: "t1-server-n2-0"}, p)
			return apierrors.IsNotFound(err) || (err == nil && !p.DeletionTimestamp.IsZero())
		}
		const start = "system start --ranks=1"
		timedOut := &dmg.Result{Done: true, ExitCode: 1, Output: `{"response": null, "error": "system start failed: client: code = 510 description = \"the *control.SystemStartReq request timed out after 5m0s\"", "status": -1}`}
		f := &fakeDmg{script: map[string]*dmg.Result{"system query -v": {Done: true, Output: dmgMembers}, start: timedOut}}
		reconcileWith(f)
		markServersReady("n1", "n2")
		reconcileWith(f)

		By("another rank on the node is joined: the pod is left alone and a human is told")
		f.set("system query -v", &dmg.Result{Done: true, Output: `{"response": {"members": [
		  {"addr": "10.0.0.1:10001", "state": "joined", "rank": 0, "uuid": "u0", "fault_domain": "/n1"},
		  {"addr": "10.0.0.2:10001", "state": "errored", "rank": 1, "uuid": "u1", "fault_domain": "/n2"},
		  {"addr": "10.0.0.2:10001", "state": "joined", "rank": 2, "uuid": "u2", "fault_domain": "/n2"}]}, "error": null, "status": 0}`})
		mkPod()
		reconcileWith(f)
		Expect(f.count(start)).To(Equal(1))
		Expect(podGone()).To(BeFalse(), "a joined engine shares the pod")

		By("every rank on the node is down: the start timed out, so the pod is deleted")
		resetEngineRestarts()
		f.set("system query -v", &dmg.Result{Done: true, Output: `{"response": {"members": [
		  {"addr": "10.0.0.1:10001", "state": "joined", "rank": 0, "uuid": "u0", "fault_domain": "/n1"},
		  {"addr": "10.0.0.2:10001", "state": "excluded", "rank": 1, "uuid": "u1", "fault_domain": "/n2"}]}, "error": null, "status": 0}`})
		reconcileWith(f)
		Expect(f.count(start)).To(Equal(2))
		Expect(podGone()).To(BeTrue())

		By("the count survives the pod being out of the candidates while it restarts")
		sts := &appsv1.StatefulSet{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: "daos-test", Name: "t1-server-n2"}, sts)).To(Succeed())
		sts.Status.ReadyReplicas = 0
		Expect(k8sClient.Status().Update(ctx, sts)).To(Succeed())
		reconcileWith(f)
		markServersReady("n2")
		engineRestartInterval = 0
		for range 4 {
			reconcileWith(f)
		}
		Expect(f.count(start)).To(Equal(1+engineRestartMax), "three attempts for this outage, not three more after the pod came back")
	})

	It("is not Ready while an engine never registered, even if every registered rank joined (#37)", func() {
		// mixed-2engine on the CI cluster (2026-10-05): engine 1 of each node died before it
		// registered, so "3 ranks joined" of 3 registered read as Ready with half the engines gone
		f := &fakeDmg{script: map[string]*dmg.Result{"system query -v": {Done: true, Output: dmgMembers}}}
		sys := getSys()
		sys.Spec.Engines = append(sys.Spec.Engines, sys.Spec.Engines[0])
		sys.Spec.Engines[0].BdevList, sys.Spec.Engines[1].BdevList = []string{"0000:03:00.0"}, []string{"0000:04:00.0"}
		Expect(k8sClient.Update(ctx, sys)).To(Succeed())
		reconcileWith(f)
		markServersReady("n1", "n2")
		reconcileWith(f)
		sys = getSys()
		Expect(sys.Status.RanksJoined).To(Equal(sys.Status.RanksTotal), "every registered rank joined")
		Expect(cond(sys, daosv1alpha1.ConditionEnginesReady).Reason).To(Equal("EnginesDown"))
		c := cond(sys, daosv1alpha1.ConditionReady)
		Expect(c.Status).To(Equal(metav1.ConditionFalse))
		Expect(c.Reason).To(Equal("EnginesDown"))
		Expect(c.Message).To(ContainSubstring("see condition EnginesReady"))
	})

	It("refuses bdev tiers that mix real NVMe with emulated devices, which DAOS 2.8 rejects", func() {
		// daos_server: storage: code = 309 "bdev tiers found with both emulated and non-emulated NVMe
		// types specified" (src/control/server/storage/config.go). The tiers profile crash-looped on it.
		bad := &daosv1alpha1.DaosSystem{ObjectMeta: metav1.ObjectMeta{Name: "t1-mixtiers"},
			Spec: daosv1alpha1.DaosSystemSpec{Version: "2.8.0", Images: daosv1alpha1.ImagesSpec{Server: "s", Agent: "a", Admin: "d"},
				Engines: []daosv1alpha1.EngineSpec{{Targets: 4, ScmSizeGiB: 4, BdevTiers: []daosv1alpha1.BdevTierSpec{
					{Class: "nvme", Roles: []string{"wal", "meta"}},
					{Class: "kdev", Roles: []string{"data"}, BdevList: []string{"/dev/sdb"}}}}}}}
		err := k8sClient.Create(ctx, bad)
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("cannot mix nvme with kdev or file"))
		ok := bad.DeepCopy()
		ok.ResourceVersion = ""
		ok.Spec.Engines[0].BdevTiers[1] = daosv1alpha1.BdevTierSpec{Class: "nvme", Roles: []string{"data"}}
		Expect(k8sClient.Create(ctx, ok)).To(Succeed(), "all-nvme tiers are fine")
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, ok) })
		// NVMe in front of HDDs, both through the kernel: the shape that ran on da1~4 (2026-09-28)
		hdd := bad.DeepCopy()
		hdd.Name, hdd.ResourceVersion = "t1-kdevtiers", ""
		hdd.Spec.Engines[0].BdevTiers[0] = daosv1alpha1.BdevTierSpec{Class: "kdev", Roles: []string{"wal", "meta"}, BdevList: []string{"/dev/nvme0n1"}}
		Expect(k8sClient.Create(ctx, hdd)).To(Succeed(), "all-kdev tiers (NVMe and HDD through the kernel) are fine")
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, hdd) })
	})

	It("does not judge engines before the membership is known", func() {
		f := &fakeDmg{script: map[string]*dmg.Result{}}
		reconcileWith(f)
		Expect(cond(getSys(), daosv1alpha1.ConditionEnginesReady).Status).To(Equal(metav1.ConditionUnknown))
	})

	It("mounts the node's sssd pipes into the client agent only when hostSSSD is on", func() {
		pipes := func() (*corev1.HostPathVolumeSource, *corev1.VolumeMount) {
			ds := &appsv1.DaemonSet{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: "daos-test", Name: "t1-agent"}, ds)).To(Succeed())
			var hp *corev1.HostPathVolumeSource
			var m *corev1.VolumeMount
			for _, v := range ds.Spec.Template.Spec.Volumes {
				if v.Name == "sss-pipes" {
					hp = v.HostPath
				}
			}
			for i, vm := range ds.Spec.Template.Spec.Containers[0].VolumeMounts {
				if vm.Name == "sss-pipes" {
					m = &ds.Spec.Template.Spec.Containers[0].VolumeMounts[i]
				}
			}
			return hp, m
		}
		sys := &daosv1alpha1.DaosSystem{}
		Expect(k8sClient.Get(ctx, nn, sys)).To(Succeed())
		sys.Spec.ClientAgent = daosv1alpha1.ClientAgentSpec{Enabled: true, NodeSelector: map[string]string{"daos.gluesys.com/gpu": "true"}}
		Expect(k8sClient.Update(ctx, sys)).To(Succeed())
		reconcileOnce()
		hp, m := pipes()
		Expect(hp).To(BeNil())
		Expect(m).To(BeNil())

		Expect(k8sClient.Get(ctx, nn, sys)).To(Succeed())
		sys.Spec.ClientAgent.HostSSSD = true
		Expect(k8sClient.Update(ctx, sys)).To(Succeed())
		reconcileOnce()
		hp, m = pipes()
		Expect(hp).NotTo(BeNil())
		Expect(hp.Path).To(Equal("/var/lib/sss/pipes"))
		Expect(*hp.Type).To(Equal(corev1.HostPathDirectoryOrCreate), "a node without sssd still runs its agent")
		Expect(m).NotTo(BeNil())
		Expect(m.MountPath).To(Equal("/var/lib/sss/pipes"))
		Expect(m.ReadOnly).To(BeTrue())

		Expect(k8sClient.Get(ctx, nn, sys)).To(Succeed())
		sys.Spec.ClientAgent.HostSSSD = false
		Expect(k8sClient.Update(ctx, sys)).To(Succeed())
		reconcileOnce()
		hp, m = pipes()
		Expect(hp).To(BeNil(), "turning it off takes the mount away again")
		Expect(m).To(BeNil())
	})

	It("runs one client agent per selected node when spec.clientAgent is on", func() {
		sys := &daosv1alpha1.DaosSystem{}
		Expect(k8sClient.Get(ctx, nn, sys)).To(Succeed())
		sys.Spec.ClientAgent = daosv1alpha1.ClientAgentSpec{Enabled: true, NodeSelector: map[string]string{"daos.gluesys.com/gpu": "true"}}
		Expect(k8sClient.Update(ctx, sys)).To(Succeed())
		reconcileOnce()
		ds := &appsv1.DaemonSet{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: "daos-test", Name: "t1-agent"}, ds)).To(Succeed())
		Expect(ds.Spec.Template.Spec.NodeSelector).To(HaveKeyWithValue("daos.gluesys.com/gpu", "true"))
		Expect(ds.Spec.Template.Spec.HostNetwork).To(BeTrue(), "the agent hands out host interface names")
		var sock *corev1.HostPathVolumeSource
		for _, v := range ds.Spec.Template.Spec.Volumes {
			if v.Name == "agentsock" {
				sock = v.HostPath
			}
		}
		Expect(sock).NotTo(BeNil())
		Expect(sock.Path).To(Equal("/var/run/daos-operator/agent/t1"),
			"one directory per system, and outside /var/run/daos_agent which the host service deletes on stop (#33)")
		Expect(*sock.Type).To(Equal(corev1.HostPathDirectoryOrCreate))
		Expect(ds.Spec.Template.Spec.Containers[0].Image).To(Equal(sys.Spec.Images.Agent))
		// a socket file left on the hostPath by a previous agent blocks the new
		// one for good ("dRPC socket file is already in use")
		Expect(ds.Spec.Template.Spec.InitContainers).To(HaveLen(1))
		Expect(strings.Join(ds.Spec.Template.Spec.InitContainers[0].Command, " ")).To(ContainSubstring("rm -f /var/run/daos_agent/daos_agent.sock"))
		Expect(ds.OwnerReferences).To(HaveLen(1))
		c := cond(getSys(), daosv1alpha1.ConditionClientAgent)
		Expect(c).NotTo(BeNil())
		Expect(c.Reason).To(Equal("NoNodes"), "envtest runs no DaemonSet controller, so desired stays 0")

		// the socket can be deleted under a running agent (the host's
		// daos_agent.service owns /var/run/daos_agent via RuntimeDirectory and
		// systemd wipes it on stop); clients then fail while the pod looks fine
		lp := ds.Spec.Template.Spec.Containers[0].LivenessProbe
		Expect(lp).NotTo(BeNil(), "the agent must not stay up without its socket (#33)")
		Expect(strings.Join(lp.Exec.Command, " ")).To(ContainSubstring("/var/run/daos_agent/daos_agent.sock"))

		// pod-network clients (chart-deployed pods that cannot ask for hostNetwork)
		sys = getSys()
		sys.Spec.ClientAgent.HostNetwork = new(false)
		Expect(k8sClient.Update(ctx, sys)).To(Succeed())
		reconcileOnce()
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: "daos-test", Name: "t1-agent"}, ds)).To(Succeed())
		Expect(ds.Spec.Template.Spec.HostNetwork).To(BeFalse())
		Expect(ds.Spec.Template.Spec.DNSPolicy).To(Equal(corev1.DNSClusterFirst))
		// ...which an RDMA provider cannot serve: the pod network has no IB interface
		c = cond(getSys(), daosv1alpha1.ConditionClientAgent)
		Expect(c.Reason).To(Equal("PodNetworkNeedsTCP"), "the test system runs the default verbs provider")
		Expect(c.Message).To(ContainSubstring(`"ofi+verbs;ofi_rxm"`))
		sys = getSys()
		sys.Spec.Provider = "ofi+tcp"
		Expect(k8sClient.Update(ctx, sys)).To(Succeed())
		reconcileOnce()
		Expect(cond(getSys(), daosv1alpha1.ConditionClientAgent).Reason).To(Equal("NoNodes"), "tcp is fine in the pod network")

		// switching it off removes the DaemonSet
		sys = getSys()
		sys.Spec.ClientAgent.Enabled = false
		Expect(k8sClient.Update(ctx, sys)).To(Succeed())
		reconcileOnce()
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: "daos-test", Name: "t1-agent"}, &appsv1.DaemonSet{})).NotTo(Succeed())
	})

	It("isolates client telemetry config, shares IPC, and removes the endpoint on disable", func() {
		sys := getSys()
		sys.Spec.ClientAgent = daosv1alpha1.ClientAgentSpec{Enabled: true, Telemetry: daosv1alpha1.ClientTelemetrySpec{Enabled: true}}
		Expect(k8sClient.Update(ctx, sys)).To(Succeed())
		reconcileOnce()
		key := types.NamespacedName{Namespace: "daos-test", Name: "t1-agent"}
		ds := &appsv1.DaemonSet{}
		Expect(k8sClient.Get(ctx, key, ds)).To(Succeed())
		Expect(ds.Spec.Template.Spec.HostIPC).To(BeTrue())
		Expect(ds.Spec.Template.Spec.HostPID).To(BeTrue())
		Expect(ds.Spec.Template.Spec.Containers[0].Ports[0].ContainerPort).To(Equal(int32(9192)))
		// an exporter that lost its bind does not try again: once the port is
		// free, liveness restarts the agent; a listener's HTTP answer is not judged
		probe := strings.Join(ds.Spec.Template.Spec.Containers[0].LivenessProbe.Exec.Command, " ")
		Expect(probe).To(ContainSubstring("/var/run/daos_agent/daos_agent.sock"))
		Expect(probe).To(ContainSubstring(":23E8 [0-9A-F]+:0000 0A "), "9192 in /proc/net/tcp")
		Expect(probe).NotTo(ContainSubstring("curl"))
		hash := ds.Spec.Template.Annotations["daos.gluesys.com/agent-config-hash"]
		Expect(hash).NotTo(BeEmpty())
		cm := &corev1.ConfigMap{}
		Expect(k8sClient.Get(ctx, key, cm)).To(Succeed())
		Expect(cm.Data["daos_agent.yml"]).NotTo(ContainSubstring("telemetry_enabled"))
		Expect(agentConfigOf(ctx, ds).Data["daos_agent.yml"]).To(ContainSubstring("telemetry_port: 9192"))
		key.Name = "t1-agent-metrics"
		svc := &corev1.Service{}
		Expect(k8sClient.Get(ctx, key, svc)).To(Succeed())
		Expect(svc.Spec.ClusterIP).To(Equal(corev1.ClusterIPNone))
		Expect(svc.Spec.Selector).To(HaveKeyWithValue(daosv1alpha1.LabelRole, "client-agent"))
		sys = getSys()
		sys.Spec.ClientAgent.Telemetry.Port = 9292
		Expect(k8sClient.Update(ctx, sys)).To(Succeed())
		reconcileOnce()
		key.Name = "t1-agent"
		Expect(k8sClient.Get(ctx, key, ds)).To(Succeed())
		Expect(ds.Spec.Template.Annotations["daos.gluesys.com/agent-config-hash"]).NotTo(Equal(hash))
		Expect(ds.Spec.Template.Spec.Containers[0].Ports[0].ContainerPort).To(Equal(int32(9292)))
		Expect(strings.Join(ds.Spec.Template.Spec.Containers[0].LivenessProbe.Exec.Command, " ")).To(ContainSubstring(":244C [0-9A-F]+:0000 0A "))
		sys = getSys()
		sys.Spec.ClientAgent.Telemetry.Enabled = false
		Expect(k8sClient.Update(ctx, sys)).To(Succeed())
		reconcileOnce()
		Expect(k8sClient.Get(ctx, key, ds)).To(Succeed())
		Expect(ds.Spec.Template.Spec.HostIPC).To(BeFalse())
		Expect(ds.Spec.Template.Spec.HostPID).To(BeFalse())
		Expect(ds.Spec.Template.Spec.Containers[0].Ports).To(BeEmpty())
		Expect(ds.Spec.Template.Spec.Containers[0].LivenessProbe.Exec.Command).To(Equal([]string{"test", "-S", "/var/run/daos_agent/daos_agent.sock"}))
		// without telemetry the hash follows the shared config, so its changes still roll the agents
		plain := ds.Spec.Template.Annotations["daos.gluesys.com/agent-config-hash"]
		Expect(plain).NotTo(BeEmpty())
		Expect(plain).NotTo(Equal(hash))
		key.Name = "t1-agent-metrics"
		Expect(k8sClient.Get(ctx, key, svc)).NotTo(Succeed())
		Expect(agentConfigOf(ctx, ds).Data["daos_agent.yml"]).NotTo(ContainSubstring("telemetry_enabled"))
	})

	It("mounts each client agent config version by name and prunes old ones after the rollout", func() {
		sys := getSys()
		sys.Spec.ClientAgent = daosv1alpha1.ClientAgentSpec{Enabled: true}
		Expect(k8sClient.Update(ctx, sys)).To(Succeed())
		// an agent DaemonSet from before config versioning mounted this one...
		legacy := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "t1-agent-telemetry", Namespace: "daos-test"}}
		Expect(controllerutil.SetControllerReference(sys, legacy, k8sClient.Scheme())).To(Succeed())
		Expect(k8sClient.Create(ctx, legacy)).To(Succeed())
		// ...while these only look like ours and must survive every prune
		foreign := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "t1-agent-config-0000000000", Namespace: "daos-test",
			Labels: map[string]string{daosv1alpha1.LabelSystem: "t1", daosv1alpha1.LabelRole: "client-agent-config"}}}
		Expect(k8sClient.Create(ctx, foreign)).To(Succeed())
		reconcileOnce()
		key := types.NamespacedName{Namespace: "daos-test", Name: "t1-agent"}
		ds := &appsv1.DaemonSet{}
		Expect(k8sClient.Get(ctx, key, ds)).To(Succeed())
		v1 := agentConfigOf(ctx, ds)
		Expect(v1.Name).To(HavePrefix("t1-agent-config-"))
		Expect(v1.Immutable).NotTo(BeNil())
		Expect(*v1.Immutable).To(BeTrue(), "a name stands for one content, so kubelet can never hand a new pod an older copy")
		shared := &corev1.ConfigMap{}
		Expect(k8sClient.Get(ctx, key, shared)).To(Succeed())
		Expect(v1.Data).To(Equal(shared.Data))
		Expect(v1.Name).To(HaveSuffix(ds.Spec.Template.Annotations["daos.gluesys.com/agent-config-hash"][:10]))

		By("a config change mounts a new version and keeps the old one while pods may still use it")
		sys = getSys()
		sys.Spec.ClientAgent.Telemetry.Enabled = true
		Expect(k8sClient.Update(ctx, sys)).To(Succeed())
		reconcileOnce()
		Expect(k8sClient.Get(ctx, key, ds)).To(Succeed())
		v2 := agentConfigOf(ctx, ds)
		Expect(v2.Name).NotTo(Equal(v1.Name))
		Expect(v2.Data["daos_agent.yml"]).To(ContainSubstring("telemetry_enabled: true"))
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(v1), &corev1.ConfigMap{})).To(Succeed(), "envtest runs no DaemonSet controller: the rollout never finishes")
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(legacy), &corev1.ConfigMap{})).To(Succeed())

		By("once every agent runs the current template, older versions go")
		ds.Status = appsv1.DaemonSetStatus{ObservedGeneration: ds.Generation, DesiredNumberScheduled: 1,
			CurrentNumberScheduled: 1, UpdatedNumberScheduled: 1, NumberReady: 1, NumberAvailable: 1}
		Expect(k8sClient.Status().Update(ctx, ds)).To(Succeed())
		reconcileOnce()
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(v1), &corev1.ConfigMap{})).NotTo(Succeed())
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(legacy), &corev1.ConfigMap{})).NotTo(Succeed())
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(v2), &corev1.ConfigMap{})).To(Succeed())
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(foreign), &corev1.ConfigMap{})).To(Succeed(), "not owned by this system")

		By("a same-named ConfigMap someone else owns is left alone")
		other := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "t1-agent-telemetry", Namespace: "daos-test"}}
		Expect(k8sClient.Create(ctx, other)).To(Succeed())
		reconcileOnce()
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(other), &corev1.ConfigMap{})).To(Succeed())

		By("switching the agent off removes every version")
		sys = getSys()
		sys.Spec.ClientAgent.Enabled = false
		Expect(k8sClient.Update(ctx, sys)).To(Succeed())
		reconcileOnce()
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(v2), &corev1.ConfigMap{})).NotTo(Succeed())
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(foreign), &corev1.ConfigMap{})).To(Succeed())
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(other), &corev1.ConfigMap{})).To(Succeed())
	})

	It("creates one pinned server StatefulSet per rendered node (#9)", func() {
		reconcileOnce()
		sts := &appsv1.StatefulSet{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: "daos-test", Name: "t1-server-n2"}, sts)).To(Succeed())
		Expect(*sts.Spec.Replicas).To(Equal(int32(1)))
		Expect(sts.Spec.UpdateStrategy.Type).To(Equal(appsv1.OnDeleteStatefulSetStrategyType), "no automatic engine restarts")
		pod := sts.Spec.Template.Spec
		Expect(pod.HostNetwork).To(BeTrue())
		Expect(pod.Affinity.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution.NodeSelectorTerms[0].MatchFields[0].Values).To(Equal([]string{"n2"}))
		c := pod.Containers[0]
		Expect(c.Image).To(Equal("s"))
		Expect(*c.SecurityContext.Privileged).To(BeTrue())
		Expect(c.Resources.Requests.Memory().String()).To(Equal("34Gi"), "tmpfs 32Gi + 2Gi overhead")
		Expect(c.Resources.Requests.Cpu().String()).To(Equal("11"), "8 targets + 2 helpers + 1")
		hp := c.Resources.Limits[corev1.ResourceName("hugepages-2Mi")]
		Expect(hp.String()).To(Equal("16Gi"), "8192 x 2Mi")
		Expect(c.LivenessProbe).To(BeNil())
		Expect(c.ReadinessProbe.TCPSocket.Port.IntValue()).To(Equal(10001))
		var mounts []string
		for _, m := range c.VolumeMounts {
			mounts = append(mounts, m.MountPath)
		}
		Expect(c.TerminationMessagePolicy).To(Equal(corev1.TerminationMessageFallbackToLogsOnError),
			"a server that exits at start must leave its error in the pod status for ServersReady")
		Expect(mounts).To(ContainElements("/etc/daos/daos_server.yml", "/var/daos", "/var/log/daos", "/dev/hugepages", "/dev", "/sys", "/var/run/daos_server", "/lib/modules"))
		// SPDK setup.sh runs modprobe for uio_pci_generic/vfio-pci and aborts (set -e) without the
		// host module tree, leaving NVMe on the kernel driver (2026-10-02, exaci5-3a)
		Expect(c.VolumeMounts).To(ContainElement(corev1.VolumeMount{Name: "modules", MountPath: "/lib/modules", ReadOnly: true}))
		for _, v := range pod.Volumes {
			switch v.Name {
			case "config":
				Expect(v.ConfigMap.Name).To(Equal("t1-server-n2"))
			case "data":
				Expect(v.HostPath.Path).To(Equal("/var/daos/t1"))
			}
		}
		Expect(sts.OwnerReferences).To(HaveLen(1))
		err := k8sClient.Get(ctx, types.NamespacedName{Namespace: "daos-test", Name: "t1-server-n3"}, &appsv1.StatefulSet{})
		Expect(err).To(HaveOccurred(), "no workload for a node without facts")

		sys := &daosv1alpha1.DaosSystem{}
		Expect(k8sClient.Get(ctx, nn, sys)).To(Succeed())
		sr := meta.FindStatusCondition(sys.Status.Conditions, daosv1alpha1.ConditionServersReady)
		Expect(sr).NotTo(BeNil())
		Expect(sr.Status).To(Equal(metav1.ConditionFalse), "envtest runs no StatefulSet controller, so no pods")
		Expect(sr.Reason).To(Equal("PodsNotReady"))
		for _, nc := range sys.Status.NodeConfigs {
			if nc.Node == "n1" {
				Expect(nc.Workload).To(Equal("t1-server-n1"))
				Expect(nc.ServerReady).To(BeFalse())
			}
		}
		r := meta.FindStatusCondition(sys.Status.Conditions, daosv1alpha1.ConditionReady)
		Expect(r.Reason).To(Equal("ServersNotReady"))
		Expect(meta.FindStatusCondition(sys.Status.Conditions, daosv1alpha1.ConditionFormatted).Reason).To(Equal("NoRunner"), "no Dmg runner in this test")

		By("honouring spec.server.resources and host paths")
		sys.Spec.Server.DataHostPath = "/data/daos"
		sys.Spec.Server.Resources = &corev1.ResourceRequirements{Requests: corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("4Gi")}}
		Expect(k8sClient.Update(ctx, sys)).To(Succeed())
		reconcileOnce()
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: "daos-test", Name: "t1-server-n2"}, sts)).To(Succeed())
		Expect(sts.Spec.Template.Spec.Containers[0].Resources.Requests.Memory().String()).To(Equal("4Gi"))
		for _, v := range sts.Spec.Template.Spec.Volumes {
			if v.Name == "data" {
				Expect(v.HostPath.Path).To(Equal("/data/daos"))
			}
		}
	})

	It("never formats by itself: reports pendingFormat, formats once after approval, then mirrors membership (#10)", func() {
		f := &fakeDmg{script: map[string]*dmg.Result{}}
		By("probe still running: nothing decided yet")
		res := reconcileWith(f)
		Expect(res.RequeueAfter).To(Equal(requeueProbe))
		Expect(f.count("system query -v")).To(Equal(1))
		Expect(cond(getSys(), daosv1alpha1.ConditionFormatted).Reason).To(Equal("Probing"))

		By("dmg says uninitialized -> pendingFormat, no format call")
		f.set("system query -v", &dmg.Result{Done: true, ExitCode: 1, Output: "some log line\n" + `{"level":"warn","detail":{"status":0}}` + "\n" + dmgUninitialized})
		reconcileWith(f)
		sys := getSys()
		Expect(sys.Status.PendingFormat).To(BeTrue())
		Expect(sys.Status.Formatted).To(BeFalse())
		c := cond(sys, daosv1alpha1.ConditionFormatted)
		Expect(c.Status).To(Equal(metav1.ConditionFalse))
		Expect(c.Reason).To(Equal("AwaitingApproval"))
		Expect(c.Message).To(ContainSubstring("kubectl annotate daossystem t1 " + daosv1alpha1.AnnotationFormatApproved + "=true"))
		Expect(f.count("storage format")).To(BeZero())
		// n3 has no facts -> ServersNotReady wins over AwaitingFormat? no: n3 is not rendered, so servers=all rendered
		Expect(cond(sys, daosv1alpha1.ConditionReady).Reason).To(Equal("ServersNotReady"), "pods not Ready in envtest")

		By("approval with servers not ready is refused")
		approve()
		reconcileWith(f)
		Expect(f.count("storage format")).To(BeZero())
		Expect(cond(getSys(), daosv1alpha1.ConditionFormatted).Reason).To(Equal("AwaitingServers"))

		By("approval with all servers ready runs dmg storage format exactly once")
		markServersReady("n1", "n2")
		f.set("storage format", &dmg.Result{Done: true, ExitCode: 0, Output: dmgFormatOK})
		reconcileWith(f)
		Expect(f.count("storage format")).To(Equal(1))
		sys = getSys()
		Expect(sys.Status.Formatted).To(BeTrue())
		Expect(sys.Status.PendingFormat).To(BeFalse())
		Expect(sys.Status.FormatTime).NotTo(BeNil())
		Expect(sys.Annotations).NotTo(HaveKey(daosv1alpha1.AnnotationFormatApproved), "one-shot approval is consumed")
		Expect(cond(sys, daosv1alpha1.ConditionFormatted).Status).To(Equal(metav1.ConditionTrue))
		spec := f.specs[len(f.specs)-1]
		Expect(spec.Name).To(Equal("t1-dmg-format"))
		Expect(spec.Image).To(Equal("d"))
		Expect(spec.ControlConfigMap).To(Equal("t1-control"))

		By("membership is copied from dmg system query")
		f.set("system query -v", &dmg.Result{Done: true, Output: dmgMembers})
		res = reconcileWith(f)
		Expect(f.count("storage format")).To(Equal(1), "no second format")
		sys = getSys()
		Expect(sys.Status.RanksTotal).To(Equal(int32(2)))
		Expect(sys.Status.RanksJoined).To(Equal(int32(2)))
		Expect(sys.Status.Ranks).To(Equal([]daosv1alpha1.RankStatus{{Rank: 0, Node: "n1", State: "joined"}, {Rank: 1, Node: "n2", State: "joined"}}))
		Expect(cond(sys, daosv1alpha1.ConditionReady).Status).To(Equal(metav1.ConditionTrue))
		Expect(res.RequeueAfter).To(Equal(requeueMembership))

		By("the leader query in the same pod reports the management service (#34)")
		f.set("system query -v", &dmg.Result{Done: true, Output: dmgMembers + "\n" + dmgLeaderOK})
		reconcileWith(f)
		sys = getSys()
		Expect(f.last("-dmg-query").Then).To(Equal([]string{"system", "leader-query"}))
		Expect(cond(sys, daosv1alpha1.ConditionManagementService).Status).To(Equal(metav1.ConditionTrue))
		Expect(cond(sys, daosv1alpha1.ConditionManagementService).Message).To(ContainSubstring("leader 10.0.0.1:10001"))

		By("membership keeps answering without quorum, so only that condition flips")
		f.set("system query -v", &dmg.Result{Done: true, Output: dmgMembers + "\n" + dmgLeaderNoQuorum})
		reconcileWith(f)
		sys = getSys()
		Expect(cond(sys, daosv1alpha1.ConditionManagementService).Status).To(Equal(metav1.ConditionFalse))
		Expect(cond(sys, daosv1alpha1.ConditionManagementService).Reason).To(Equal("NoQuorum"))
		Expect(sys.Status.RanksJoined).To(Equal(int32(2)), "the membership answer is unchanged")
		Expect(cond(sys, daosv1alpha1.ConditionReady).Status).To(Equal(metav1.ConditionTrue), "the data path is unaffected")
		f.set("system query -v", &dmg.Result{Done: true, Output: dmgMembers + "\n" + dmgLeaderOK})
		reconcileWith(f)
		Expect(cond(getSys(), daosv1alpha1.ConditionManagementService).Status).To(Equal(metav1.ConditionTrue))

		By("a rank in awaitformat (expansion) re-opens the gate and formats that rank alone")
		f.set("system query -v", &dmg.Result{Done: true, Output: dmgMembersAwait})
		reconcileWith(f)
		sys = getSys()
		Expect(sys.Status.PendingFormat).To(BeTrue())
		Expect(sys.Status.RanksJoined).To(Equal(int32(1)))
		Expect(cond(sys, daosv1alpha1.ConditionReady).Reason).To(Equal("RanksNotJoined"))
		f.set("-l 10.0.0.2 storage format", &dmg.Result{Done: true, ExitCode: 0, Output: dmgFormatOK})
		approve()
		reconcileWith(f)
		Expect(f.count("-l 10.0.0.2 storage format")).To(Equal(1), "only the rank awaiting format")
		Expect(f.count("storage format")).To(Equal(1), "the first, system-wide format and no other")
		Expect(getSys().Annotations).NotTo(HaveKey(daosv1alpha1.AnnotationFormatApproved))

		By("a stale approval is dropped when nothing is pending")
		f.set("system query -v", &dmg.Result{Done: true, Output: dmgMembers})
		reconcileWith(f)
		approve()
		reconcileWith(f)
		sys = getSys()
		Expect(sys.Status.PendingFormat).To(BeFalse())
		Expect(sys.Annotations).NotTo(HaveKey(daosv1alpha1.AnnotationFormatApproved))
		Expect(f.count("storage format")).To(Equal(1))
		Expect(f.count("-l 10.0.0.2 storage format")).To(Equal(1))

		By("an unreachable management service leaves the last known state and says Unknown")
		f.set("system query -v", &dmg.Result{Done: true, ExitCode: 1, Output: dmgUnreachable})
		reconcileWith(f)
		sys = getSys()
		Expect(sys.Status.Formatted).To(BeTrue())
		Expect(cond(sys, daosv1alpha1.ConditionFormatted).Status).To(Equal(metav1.ConditionUnknown))
		Expect(cond(sys, daosv1alpha1.ConditionFormatted).Reason).To(Equal("ManagementUnreachable"))
	})

	It("renders one bdev tier per spec tier, taking each tier's devices from its own node annotation (#29)", func() {
		sys := getSys()
		sys.Spec.Engines[0].BdevTiers = []daosv1alpha1.BdevTierSpec{
			{Class: "kdev", Roles: []string{"wal", "meta"}},
			{Class: "kdev", Roles: []string{"data"}},
		}
		Expect(k8sClient.Update(ctx, sys)).To(Succeed())

		By("a node annotated for only the first tier is reported as waiting, not rendered")
		reconcileOnce()
		for _, nc := range getSys().Status.NodeConfigs {
			if nc.Node == "n1" {
				Expect(nc.Ready).To(BeFalse())
				Expect(nc.Message).To(ContainSubstring("bdev-list-1"))
			}
		}

		By("annotating both tiers renders both, each with its own roles")
		n1 := &corev1.Node{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: "n1"}, n1)).To(Succeed())
		n1.Annotations[daosv1alpha1.AnnotationBdevListTierPrefix+"0"] = "/dev/disk/by-id/nvme-WAL"
		n1.Annotations[daosv1alpha1.AnnotationBdevListTierPrefix+"1"] = "/dev/disk/by-id/wwn-1,/dev/disk/by-id/wwn-2"
		Expect(k8sClient.Update(ctx, n1)).To(Succeed())
		reconcileOnce()

		cm := &corev1.ConfigMap{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: "daos-test", Name: "t1-server-n1"}, cm)).To(Succeed())
		yml := cm.Data["daos_server.yml"]
		Expect(yml).To(ContainSubstring("bdev_roles: [wal, meta]"))
		Expect(yml).To(ContainSubstring("bdev_roles: [data]"))
		Expect(yml).To(ContainSubstring(`- "/dev/disk/by-id/nvme-WAL"`))
		Expect(yml).To(ContainSubstring(`- "/dev/disk/by-id/wwn-2"`))
		Expect(yml).NotTo(ContainSubstring("bdev_roles: [wal, meta, data]"), "tiers replace the single all-roles tier")

		for _, nc := range getSys().Status.NodeConfigs {
			if nc.Node == "n1" {
				Expect(nc.Ready).To(BeTrue())
				Expect(nc.BdevCount).To(Equal(int32(3)), "devices are counted across tiers")
			}
		}
	})

	It("keeps the management service on the node already running it when a node is added (daos-images #1)", func() {
		reconcileOnce()
		sys := getSys()
		Expect(sys.Status.MsReplicaNodes).To(Equal([]string{"n1"}))

		By("a node whose name sorts before the MS replica joins later")
		mkNode(ctx, "a0", "10.0.0.9", map[string]string{
			daosv1alpha1.AnnotationFabricIface: "eth0",
			daosv1alpha1.AnnotationBdevList:    "0000:06:00.0",
			daosv1alpha1.AnnotationBdevDSN:     "0000:06:00.0=DSN7"})
		defer func() { _ = k8sClient.Delete(ctx, &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "a0"}}) }()
		reconcileOnce()
		sys = getSys()
		Expect(sys.Status.MsReplicaNodes).To(Equal([]string{"n1"}), "the role does not move to a node added later")

		cm := &corev1.ConfigMap{}
		for _, n := range []string{"n1", "n2", "a0"} {
			Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: "daos-test", Name: "t1-server-" + n}, cm)).To(Succeed())
			Expect(cm.Data["daos_server.yml"]).To(ContainSubstring("mgmt_svc_replicas:\n  - 10.0.0.1"),
				n+" must point at the running MS, not at itself")
		}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: "daos-test", Name: "t1-agent"}, cm)).To(Succeed())
		Expect(cm.Data["daos_agent.yml"]).To(ContainSubstring("access_points:\n  - 10.0.0.1"))
	})

	It("keeps the reason a format failed where the next query cannot erase it (#32)", func() {
		f := &fakeDmg{script: map[string]*dmg.Result{}}
		f.set("system query -v", &dmg.Result{Done: true, Output: dmgMembers})
		reconcileWith(f)
		markServersReady("n1", "n2")
		reconcileWith(f)

		By("n3 joins the node set and needs a format")
		n3 := &corev1.Node{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: "n3"}, n3)).To(Succeed())
		n3.Annotations = map[string]string{
			daosv1alpha1.AnnotationFabricIface: "eth0",
			daosv1alpha1.AnnotationBdevList:    "0000:05:00.0",
			daosv1alpha1.AnnotationBdevDSN:     "0000:05:00.0=DSN9"}
		Expect(k8sClient.Update(ctx, n3)).To(Succeed())
		reconcileWith(f)
		markServersReady("n1", "n2", "n3")
		reconcileWith(f)
		Expect(getSys().Status.PendingFormat).To(BeTrue())

		By("the format fails: status.lastFormat records it and names what to check")
		f.set("-l 10.0.0.3 storage format", &dmg.Result{Done: true, ExitCode: 1,
			Output: `{"response": null, "error": "request system does not match running system (t1 != daos_flexa)", "status": -1}`})
		approve()
		reconcileWith(f)
		sys := getSys()
		Expect(sys.Status.LastFormat).NotTo(BeNil())
		Expect(sys.Status.LastFormat.Succeeded).To(BeFalse())
		Expect(sys.Status.LastFormat.Hosts).To(Equal([]string{"10.0.0.3"}))
		Expect(sys.Status.LastFormat.Message).To(ContainSubstring("does not match running system"))
		Expect(sys.Status.LastFormat.Message).To(ContainSubstring("systemctl mask"), "the message says where to look")

		By("the next membership query rewrites the condition but keeps the failure visible")
		reconcileWith(f)
		c := cond(getSys(), daosv1alpha1.ConditionFormatted)
		Expect(c.Message).To(ContainSubstring("not formatted yet: 10.0.0.3"))
		Expect(c.Message).To(ContainSubstring("last attempt"))
		Expect(c.Message).To(ContainSubstring("does not match running system"))

		By("a successful format replaces the record")
		f.set("-l 10.0.0.3 storage format", &dmg.Result{Done: true, ExitCode: 0, Output: dmgFormatOK})
		approve()
		reconcileWith(f)
		lf := getSys().Status.LastFormat
		Expect(lf.Succeeded).To(BeTrue())
		Expect(lf.Message).To(BeEmpty())
	})

	It("formats only the node added to a system that already carries data (daos-images #1)", func() {
		f := &fakeDmg{script: map[string]*dmg.Result{}}
		By("a healthy two-rank system")
		f.set("system query -v", &dmg.Result{Done: true, Output: dmgMembers})
		reconcileWith(f)
		markServersReady("n1", "n2")
		reconcileWith(f)
		sys := getSys()
		Expect(sys.Status.Formatted).To(BeTrue())
		Expect(sys.Status.PendingFormat).To(BeFalse())
		Expect(sys.Status.RanksJoined).To(Equal(int32(2)))

		By("n3 gets its facts: we render a server for it, but dmg cannot see it -- it has no rank yet")
		n3 := &corev1.Node{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: "n3"}, n3)).To(Succeed())
		n3.Annotations = map[string]string{
			daosv1alpha1.AnnotationFabricIface: "eth0",
			daosv1alpha1.AnnotationBdevList:    "0000:05:00.0",
			daosv1alpha1.AnnotationBdevDSN:     "0000:05:00.0=DSN9"}
		Expect(k8sClient.Update(ctx, n3)).To(Succeed())
		reconcileWith(f)
		markServersReady("n1", "n2", "n3")
		reconcileWith(f)
		sys = getSys()
		Expect(sys.Status.RanksTotal).To(Equal(int32(2)), "membership stays dmg's answer")
		Expect(sys.Status.PendingFormat).To(BeTrue(), "a rendered node with no rank still needs a format")
		c := cond(sys, daosv1alpha1.ConditionFormatted)
		Expect(c.Status).To(Equal(metav1.ConditionTrue))
		Expect(c.Message).To(ContainSubstring("not formatted yet: 10.0.0.3"))
		Expect(c.Message).To(ContainSubstring("kubectl annotate daossystem t1"))
		Expect(f.count("storage format")).To(BeZero(), "nothing happens without approval")

		By("approval formats that address alone: the drives holding data are never in the host list")
		f.set("-l 10.0.0.3 storage format", &dmg.Result{Done: true, ExitCode: 0, Output: dmgFormatOK})
		approve()
		reconcileWith(f)
		Expect(f.count("storage format")).To(BeZero(), "never a system-wide format on a live system")
		Expect(f.count("-l 10.0.0.3 storage format")).To(Equal(1))
		sys = getSys()
		Expect(sys.Status.Formatted).To(BeTrue())
		Expect(sys.Status.PendingFormat).To(BeFalse())
		Expect(sys.Annotations).NotTo(HaveKey(daosv1alpha1.AnnotationFormatApproved), "one-shot")
		Expect(cond(sys, daosv1alpha1.ConditionFormatted).Message).To(ContainSubstring("10.0.0.3"))

		By("the new rank joins and the gate closes")
		f.set("system query -v", &dmg.Result{Done: true, Output: dmgMembers3})
		reconcileWith(f)
		sys = getSys()
		Expect(sys.Status.RanksJoined).To(Equal(int32(3)))
		Expect(sys.Status.PendingFormat).To(BeFalse())
		Expect(f.count("-l 10.0.0.3 storage format")).To(Equal(1), "no second format")
	})

	It("holds the query cadence so a finished Job does not immediately spawn the next one", func() {
		f := &fakeDmg{script: map[string]*dmg.Result{"system query -v": {Done: true, ExitCode: 1, Output: dmgUninitialized}}}
		r := &DaosSystemReconciler{Client: k8sClient, Scheme: k8sClient.Scheme(), Dmg: f}
		clearProbeHold(sysName)
		defer clearProbeHold(sysName)
		_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: nn})
		Expect(err).NotTo(HaveOccurred())
		res, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: nn})
		Expect(err).NotTo(HaveOccurred())
		Expect(f.count("system query -v")).To(Equal(1), "second reconcile within the hold must not run dmg")
		Expect(res.RequeueAfter).To(BeNumerically(">", 0))
		Expect(res.RequeueAfter).To(BeNumerically("<=", requeueSlow))
		clearProbeHold(sysName)
	})

	It("reports a failed format, consumes the approval and stays pending", func() {
		f := &fakeDmg{script: map[string]*dmg.Result{"system query -v": {Done: true, ExitCode: 1, Output: dmgUninitialized}}}
		reconcileWith(f)
		markServersReady("n1", "n2")
		approve()
		f.set("storage format", &dmg.Result{Done: true, ExitCode: 1, Output: dmgFormatHostErr})
		reconcileWith(f)
		sys := getSys()
		Expect(sys.Status.Formatted).To(BeFalse())
		Expect(sys.Status.PendingFormat).To(BeTrue())
		Expect(sys.Annotations).NotTo(HaveKey(daosv1alpha1.AnnotationFormatApproved))
		c := cond(sys, daosv1alpha1.ConditionFormatted)
		Expect(c.Reason).To(Equal("FormatFailed"))
		Expect(c.Message).To(ContainSubstring("10.0.0.2: storage format failed"))
		By("a second reconcile does not format again without a new approval")
		reconcileWith(f)
		Expect(f.count("storage format")).To(Equal(1))
	})

	It("fronts the servers with a headless metrics Service and renders telemetry_port (#12)", func() {
		reconcileOnce()
		svc := &corev1.Service{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: "daos-test", Name: "t1-metrics"}, svc)).To(Succeed())
		Expect(svc.Spec.ClusterIP).To(Equal(corev1.ClusterIPNone))
		Expect(svc.Spec.Selector).To(Equal(map[string]string{daosv1alpha1.LabelSystem: "t1", daosv1alpha1.LabelRole: "server"}))
		By("the Service carries its own selector labels, which the ServiceMonitor matches on")
		for k, v := range svc.Spec.Selector {
			Expect(svc.Labels).To(HaveKeyWithValue(k, v))
		}
		Expect(svc.Spec.Ports[0].Port).To(Equal(int32(9191)))
		Expect(svc.OwnerReferences).To(HaveLen(1))
		cm := &corev1.ConfigMap{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: "daos-test", Name: "t1-server-n1"}, cm)).To(Succeed())
		Expect(cm.Data["daos_server.yml"]).To(ContainSubstring("telemetry_port: 9191"))
		sys := getSys()
		c := telemetryCond(&sys.Status)
		Expect(c).NotTo(BeNil())
		Expect(c.Status).To(Equal(metav1.ConditionTrue))
		Expect(c.Reason).To(Equal("NoPrometheusOperator"), "envtest has no ServiceMonitor CRD: say so instead of failing")

		By("disabling telemetry removes the Service and the port")
		f := false
		sys.Spec.Telemetry.Enabled = &f
		Expect(k8sClient.Update(ctx, sys)).To(Succeed())
		reconcileOnce()
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: "daos-test", Name: "t1-metrics"}, svc)).NotTo(Succeed())
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: "daos-test", Name: "t1-server-n1"}, cm)).To(Succeed())
		Expect(cm.Data["daos_server.yml"]).NotTo(ContainSubstring("telemetry_port"))
		Expect(telemetryCond(&getSys().Status).Reason).To(Equal("Disabled"))
	})

	It("runs the full-stop upgrade only after approval: stop, replace pods, start, verify (#13)", func() {
		f := &fakeDmg{script: map[string]*dmg.Result{"system query -v": {Done: true, Output: dmgMembers}}}
		mkPod := func(name, image string) {
			p := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: "daos-test", Name: name,
				Labels: map[string]string{daosv1alpha1.LabelSystem: sysName, daosv1alpha1.LabelRole: "server"}},
				Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: serverContainer, Image: image}}}}
			Expect(k8sClient.Create(ctx, p)).To(Succeed())
			p.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}
			Expect(k8sClient.Status().Update(ctx, p)).To(Succeed())
		}
		DeferCleanup(func() {
			pods := &corev1.PodList{}
			_ = k8sClient.List(ctx, pods, client.InNamespace("daos-test"))
			for i := range pods.Items {
				_ = k8sClient.Delete(ctx, &pods.Items[i], client.GracePeriodSeconds(0))
			}
		})
		reconcileWith(f) // StatefulSets exist, image "s"
		markServersReady("n1", "n2")
		mkPod("t1-server-n1-0", "s")
		mkPod("t1-server-n2-0", "s")
		reconcileWith(f)
		sys := getSys()
		Expect(cond(sys, daosv1alpha1.ConditionUpgrading).Reason).To(Equal("UpToDate"))
		Expect(sys.Status.ObservedVersion).To(Equal("2.8.0"))

		By("a new image without approval only reports Pending; nothing is stopped")
		sys.Spec.Images.Server, sys.Spec.Version = "s2", "2.8.1"
		Expect(k8sClient.Update(ctx, sys)).To(Succeed())
		reconcileWith(f)
		sys = getSys()
		Expect(sys.Status.Upgrade.Phase).To(Equal(upgradePending))
		Expect(sys.Status.Upgrade.FromImage).To(Equal("s"))
		Expect(sys.Status.Upgrade.ToImage).To(Equal("s2"))
		Expect(f.count("system stop")).To(BeZero())
		Expect(sys.Status.ObservedVersion).To(Equal("2.8.0"), "version follows the pods, not the spec")
		sts := &appsv1.StatefulSet{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: "daos-test", Name: "t1-server-n1"}, sts)).To(Succeed())
		Expect(sts.Spec.Template.Spec.Containers[0].Image).To(Equal("s2"), "template updated, OnDelete keeps pods")

		By("approval -> dmg system stop")
		sys.Spec.Upgrade.Approved = true
		Expect(k8sClient.Update(ctx, sys)).To(Succeed())
		reconcileWith(f)
		sys = getSys()
		Expect(sys.Status.Upgrade.Phase).To(Equal(upgradeStopping))
		Expect(f.count("system stop")).To(Equal(1))
		Expect(cond(sys, daosv1alpha1.ConditionReady).Reason).To(Equal("Upgrading"))
		Expect(f.count("system query -v")).To(Equal(3), "three probes before approval, none while upgrading")

		By("stopped -> pods deleted -> waiting for new pods")
		f.set("system stop", &dmg.Result{Done: true, Output: dmgOK})
		reconcileWith(f)
		Expect(getSys().Status.Upgrade.Phase).To(Equal(upgradeUpdating))
		reconcileWith(f)
		sys = getSys()
		Expect(sys.Status.Upgrade.Phase).To(Equal(upgradeStarting))
		// unscheduled pods are removed by the API server at once (no kubelet in envtest)
		err := k8sClient.Get(ctx, types.NamespacedName{Namespace: "daos-test", Name: "t1-server-n1-0"}, &corev1.Pod{})
		Expect(apierrors.IsNotFound(err)).To(BeTrue(), "old pods deleted")
		reconcileWith(f)
		Expect(getSys().Status.Upgrade.Message).To(HavePrefix("0/2 server pod(s) Ready"))
		// no StatefulSet controller in envtest: bring the new pods up by hand
		mkPod("t1-server-n1-0", "s2")
		mkPod("t1-server-n2-0", "s2")

		By("all pods Ready -> dmg system start -> verify -> completed, approval consumed")
		reconcileWith(f)
		Expect(getSys().Status.Upgrade.Phase).To(Equal(upgradeStartingSystem))
		reconcileWith(f)
		Expect(f.count("system start")).To(Equal(1))
		f.set("system start", &dmg.Result{Done: true, Output: dmgOK})
		reconcileWith(f)
		Expect(getSys().Status.Upgrade.Phase).To(Equal(upgradeVerifying))

		By("verify waits for a rank excluded on a server node, but not for a retired one")
		// a server workload left on another node (n3, outside the selector) holds no rank of
		// the retired node: it must not hold the upgrade back
		left := map[string]string{daosv1alpha1.LabelSystem: sysName, daosv1alpha1.LabelNode: "n3", daosv1alpha1.LabelRole: "server"}
		Expect(k8sClient.Create(ctx, &appsv1.StatefulSet{
			ObjectMeta: metav1.ObjectMeta{Namespace: "daos-test", Name: "t1-server-n3", Labels: left},
			Spec: appsv1.StatefulSetSpec{Selector: &metav1.LabelSelector{MatchLabels: left},
				Template: corev1.PodTemplateSpec{ObjectMeta: metav1.ObjectMeta{Labels: left},
					Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: serverContainer, Image: "s"}}}}}})).To(Succeed())
		DeferCleanup(func() {
			_ = k8sClient.Delete(ctx, &appsv1.StatefulSet{ObjectMeta: metav1.ObjectMeta{Namespace: "daos-test", Name: "t1-server-n3"}})
		})
		// rank 2 was excluded on a node taken out for good: DAOS 2.8 keeps it in the list
		// and it never joins, so waiting for it ran the upgrade into its timeout
		f.set("system query -v", &dmg.Result{Done: true, Output: `{"response": {"members": [
		  {"addr": "10.0.0.1:10001", "state": "joined", "rank": 0, "uuid": "u0", "fault_domain": "/n1"},
		  {"addr": "10.0.0.2:10001", "state": "adminexcluded", "rank": 1, "uuid": "u1", "fault_domain": "/n2"},
		  {"addr": "10.0.0.9:10001", "state": "adminexcluded", "rank": 2, "uuid": "u2", "fault_domain": "/gone"}]}, "error": null, "status": 0}`})
		// while that workload records the rank's address the rank may be its own: the upgrade
		// waits and names the workload, whose removal is the way out
		leftSts := &appsv1.StatefulSet{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: "daos-test", Name: "t1-server-n3"}, leftSts)).To(Succeed())
		leftSts.Annotations = map[string]string{annServerControlAddr: "10.0.0.9,10.0.0.33"}
		Expect(k8sClient.Update(ctx, leftSts)).To(Succeed())
		reconcileWith(f)
		sys = getSys()
		Expect(sys.Status.Upgrade.Phase).To(Equal(upgradeVerifying))
		Expect(sys.Status.Upgrade.Message).To(Equal("1/3 ranks joined; rank 1 adminexcluded, " +
			"rank 2 adminexcluded at 10.0.0.9 (StatefulSet t1-server-n3 is left on a node at that address; delete it if its node is out for good)"))
		leftSts.Annotations = nil
		Expect(k8sClient.Update(ctx, leftSts)).To(Succeed())
		reconcileWith(f)
		sys = getSys()
		Expect(sys.Status.Upgrade.Phase).To(Equal(upgradeVerifying))
		Expect(sys.Status.Upgrade.Message).To(Equal("1/2 ranks joined; rank 1 adminexcluded; " +
			"not counted, excluded by an administrator on a node without a server pod: rank 2 at 10.0.0.9"))
		f.set("system query -v", &dmg.Result{Done: true, Output: `{"response": {"members": [
		  {"addr": "10.0.0.1:10001", "state": "joined", "rank": 0, "uuid": "u0", "fault_domain": "/n1"},
		  {"addr": "10.0.0.2:10001", "state": "joined", "rank": 1, "uuid": "u1", "fault_domain": "/n2"},
		  {"addr": "10.0.0.9:10001", "state": "adminexcluded", "rank": 2, "uuid": "u2", "fault_domain": "/gone"}]}, "error": null, "status": 0}`})
		reconcileWith(f)
		sys = getSys()
		Expect(sys.Status.Upgrade.Phase).To(Equal(upgradeCompleted))
		Expect(sys.Status.Upgrade.Message).To(Equal("2 ranks joined on s2; " +
			"not counted, excluded by an administrator on a node without a server pod: rank 2 at 10.0.0.9"))
		Expect(sys.Status.Upgrade.FinishedAt).NotTo(BeNil())
		Expect(sys.Status.ObservedVersion).To(Equal("2.8.1"))
		Expect(sys.Spec.Upgrade.Approved).To(BeFalse(), "one-shot approval")
		Expect(cond(sys, daosv1alpha1.ConditionUpgrading).Reason).To(Equal(upgradeCompleted))
		reconcileWith(f)
		Expect(f.count("system stop")).To(Equal(2), "start + poll only; completed upgrade does not run again")
	})

	It("drops an approval given when nothing is stale, so a later image change waits again (#11)", func() {
		f := &fakeDmg{script: map[string]*dmg.Result{"system query -v": {Done: true, Output: dmgMembers}}}
		reconcileWith(f)
		p := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: "daos-test", Name: "t1-server-n1-0",
			Labels: map[string]string{daosv1alpha1.LabelSystem: sysName, daosv1alpha1.LabelRole: "server"}},
			Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: serverContainer, Image: "s"}}}}
		Expect(k8sClient.Create(ctx, p)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, p, client.GracePeriodSeconds(0)) })

		By("approval with the pods already on spec.images.server is consumed")
		sys := getSys()
		sys.Spec.Upgrade.Approved = true
		Expect(k8sClient.Update(ctx, sys)).To(Succeed())
		reconcileWith(f)
		sys = getSys()
		Expect(sys.Spec.Upgrade.Approved).To(BeFalse(), "no-op approval must not latch")
		Expect(f.count("system stop")).To(BeZero())

		By("a later image change waits for a fresh approval")
		sys.Spec.Images.Server = "s2"
		Expect(k8sClient.Update(ctx, sys)).To(Succeed())
		reconcileWith(f)
		sys = getSys()
		Expect(sys.Status.Upgrade.Phase).To(Equal(upgradePending))
		Expect(f.count("system stop")).To(BeZero())
	})

	It("fails the upgrade honestly when dmg system stop errors and drops the approval", func() {
		f := &fakeDmg{script: map[string]*dmg.Result{"system query -v": {Done: true, Output: dmgMembers},
			"system stop": {Done: true, ExitCode: 1, Output: dmgUnreachable}}}
		reconcileWith(f)
		p := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: "daos-test", Name: "t1-server-n1-0",
			Labels: map[string]string{daosv1alpha1.LabelSystem: sysName, daosv1alpha1.LabelRole: "server"}},
			Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: serverContainer, Image: "s"}}}}
		Expect(k8sClient.Create(ctx, p)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, p, client.GracePeriodSeconds(0)) })
		sys := getSys()
		sys.Spec.Images.Server, sys.Spec.Upgrade.Approved = "s2", true
		Expect(k8sClient.Update(ctx, sys)).To(Succeed())
		reconcileWith(f)
		sys = getSys()
		Expect(sys.Status.Upgrade.Phase).To(Equal(upgradeFailed))
		Expect(sys.Status.Upgrade.Message).To(ContainSubstring("dmg system stop"))
		Expect(sys.Spec.Upgrade.Approved).To(BeFalse())
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: "daos-test", Name: "t1-server-n1-0"}, p)).To(Succeed())
		Expect(p.DeletionTimestamp.IsZero()).To(BeTrue(), "no pod touched after a failed stop")
	})

	It("generates transport certificates once when allowInsecure=false and mounts them (#16)", func() {
		f := &fakeDmg{script: map[string]*dmg.Result{}}
		reconcileWith(f)
		Expect(cond(getSys(), daosv1alpha1.ConditionCertificates).Reason).To(Equal("Insecure"))
		Expect(f.last("-dmg-query").CertsSecret).To(BeEmpty())
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: "daos-test", Name: "t1-certs"}, &corev1.Secret{})).NotTo(Succeed())

		sys := getSys()
		sys.Spec.AllowInsecure = false
		Expect(k8sClient.Update(ctx, sys)).To(Succeed())
		reconcileWith(f)
		sec := &corev1.Secret{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: "daos-test", Name: "t1-certs"}, sec)).To(Succeed())
		Expect(sec.Data).To(HaveLen(7))
		Expect(sec.Data).To(HaveKey("daosCA.crt"))
		Expect(sec.Data).To(HaveKey("server.key"))
		Expect(sec.OwnerReferences).To(HaveLen(1))
		Expect(cond(getSys(), daosv1alpha1.ConditionCertificates).Reason).To(Equal("Generated"))
		first := string(sec.Data["daosCA.crt"])

		By("server pods mount CA, server cert/key and the clients directory; key is 0400")
		sts := &appsv1.StatefulSet{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: "daos-test", Name: "t1-server-n1"}, sts)).To(Succeed())
		var vol *corev1.Volume
		for i := range sts.Spec.Template.Spec.Volumes {
			if sts.Spec.Template.Spec.Volumes[i].Name == "certs" {
				vol = &sts.Spec.Template.Spec.Volumes[i]
			}
		}
		Expect(vol).NotTo(BeNil())
		Expect(vol.Secret.SecretName).To(Equal("t1-certs"))
		paths := map[string]int32{}
		for _, it := range vol.Secret.Items {
			paths[it.Path] = *it.Mode
		}
		Expect(paths).To(HaveKeyWithValue("server.key", int32(0o400)))
		Expect(paths).To(HaveKey("clients/agent.crt"))
		Expect(paths).To(HaveKey("clients/admin.crt"))
		Expect(paths).NotTo(HaveKey("admin.key"), "servers never get client private keys")
		var mounted bool
		for _, m := range sts.Spec.Template.Spec.Containers[0].VolumeMounts {
			if m.Name == "certs" && m.MountPath == "/etc/daos/certs" && m.ReadOnly {
				mounted = true
			}
		}
		Expect(mounted).To(BeTrue())
		Expect(sts.Spec.Template.Spec.Containers[0].Image).To(Equal("s"))
		cm := &corev1.ConfigMap{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: "daos-test", Name: "t1-server-n1"}, cm)).To(Succeed())
		Expect(cm.Data["daos_server.yml"]).To(ContainSubstring("allow_insecure: false"))

		By("dmg Jobs get the admin certificate set")
		q := f.last("-dmg-query")
		Expect(q.CertsSecret).To(Equal("t1-certs"))
		Expect(q.CertsFiles).To(HaveKey("admin.key"))
		Expect(q.CertsFiles).NotTo(HaveKey("server.key"))

		By("a second reconcile keeps the Secret and reports it valid")
		reconcileWith(f)
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: "daos-test", Name: "t1-certs"}, sec)).To(Succeed())
		Expect(string(sec.Data["daosCA.crt"])).To(Equal(first), "no regeneration")
		Expect(cond(getSys(), daosv1alpha1.ConditionCertificates).Reason).To(Equal("Valid"))

		By("a damaged Secret is reported, never overwritten")
		delete(sec.Data, "agent.key")
		Expect(k8sClient.Update(ctx, sec)).To(Succeed())
		reconcileWith(f)
		Expect(cond(getSys(), daosv1alpha1.ConditionCertificates).Reason).To(Equal("Invalid"))
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: "daos-test", Name: "t1-certs"}, sec)).To(Succeed())
		Expect(sec.Data).To(HaveLen(6))
	})

	It("rotates certificates only after approval, while the system is stopped (#19)", func() {
		f := &fakeDmg{script: map[string]*dmg.Result{"system query -v": {Done: true, Output: dmgMembers},
			"system stop": {Done: true, Output: dmgOK}, "system start": {Done: true, Output: dmgOK}}}
		mkPod := func(name string) {
			p := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: "daos-test", Name: name,
				Labels: map[string]string{daosv1alpha1.LabelSystem: sysName, daosv1alpha1.LabelRole: "server"}},
				Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: serverContainer, Image: "s"}}}}
			Expect(k8sClient.Create(ctx, p)).To(Succeed())
			p.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}
			Expect(k8sClient.Status().Update(ctx, p)).To(Succeed())
		}
		DeferCleanup(func() {
			pods := &corev1.PodList{}
			_ = k8sClient.List(ctx, pods, client.InNamespace("daos-test"))
			for i := range pods.Items {
				_ = k8sClient.Delete(ctx, &pods.Items[i], client.GracePeriodSeconds(0))
			}
			_ = k8sClient.Delete(ctx, &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: "daos-test", Name: "t1-certs-previous"}})
		})
		sys := getSys()
		sys.Spec.AllowInsecure = false
		Expect(k8sClient.Update(ctx, sys)).To(Succeed())
		reconcileWith(f)
		markServersReady("n1", "n2")
		mkPod("t1-server-n1-0")
		mkPod("t1-server-n2-0")
		reconcileWith(f)
		sys = getSys()
		Expect(cond(sys, daosv1alpha1.ConditionCertificates).Reason).To(Equal("Valid"))
		Expect(sys.Status.Certificates.SecretName).To(Equal("t1-certs"))
		Expect(sys.Status.Certificates.NotAfter).NotTo(BeNil())
		sec := &corev1.Secret{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: "daos-test", Name: "t1-certs"}, sec)).To(Succeed())
		first := string(sec.Data["daosCA.crt"])

		By("a fresh Secret with a short renewBeforeDays reports ExpiringSoon and how to approve")
		sys.Spec.Certificates.RenewBeforeDays = 4000 // longer than the 1095-day validity
		Expect(k8sClient.Update(ctx, sys)).To(Succeed())
		reconcileWith(f)
		c := cond(getSys(), daosv1alpha1.ConditionCertificates)
		Expect(c.Reason).To(Equal("ExpiringSoon"))
		Expect(c.Message).To(ContainSubstring(daosv1alpha1.AnnotationCertsRenewApproved + "=true"))
		Expect(f.count("system stop")).To(BeZero(), "no restart without approval")

		By("approval starts the full-stop restart with trigger CertificateRotation")
		sys = getSys()
		sys.Annotations = map[string]string{daosv1alpha1.AnnotationCertsRenewApproved: "true"}
		Expect(k8sClient.Update(ctx, sys)).To(Succeed())
		reconcileWith(f)
		sys = getSys()
		Expect(sys.Status.Upgrade.Trigger).To(Equal(triggerCerts))
		// dmg system stop answers immediately in this test, so the same pass lands in Updating
		Expect(sys.Status.Upgrade.Phase).To(Equal(upgradeUpdating))
		Expect(f.count("system stop")).To(Equal(1))
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: "daos-test", Name: "t1-certs"}, sec)).To(Succeed())
		Expect(string(sec.Data["daosCA.crt"])).To(Equal(first), "certificates are not touched before the engines stop")

		By("stopped -> Secret swapped, backup kept, every pod deleted")
		reconcileWith(f)
		sys = getSys()
		Expect(sys.Status.Upgrade.Phase).To(Equal(upgradeStarting))
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: "daos-test", Name: "t1-certs"}, sec)).To(Succeed())
		Expect(string(sec.Data["daosCA.crt"])).NotTo(Equal(first), "new CA written while stopped")
		prev := &corev1.Secret{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: "daos-test", Name: "t1-certs-previous"}, prev)).To(Succeed())
		Expect(string(prev.Data["daosCA.crt"])).To(Equal(first), "old bundle kept for rollback")
		Expect(apierrors.IsNotFound(k8sClient.Get(ctx, types.NamespacedName{Namespace: "daos-test", Name: "t1-server-n1-0"}, &corev1.Pod{}))).To(BeTrue())

		By("pods back -> start -> verify -> completed, approval consumed")
		mkPod("t1-server-n1-0")
		mkPod("t1-server-n2-0")
		reconcileWith(f)
		Expect(getSys().Status.Upgrade.Phase).To(Equal(upgradeStartingSystem))
		reconcileWith(f)
		reconcileWith(f)
		sys = getSys()
		Expect(sys.Status.Upgrade.Phase).To(Equal(upgradeCompleted))
		Expect(sys.Status.Upgrade.Message).To(ContainSubstring("restart DAOS clients"))
		Expect(sys.Annotations).NotTo(HaveKey(daosv1alpha1.AnnotationCertsRenewApproved), "one-shot approval")
		Expect(sys.Status.Certificates.RotatedAt).NotTo(BeNil())
		Expect(sys.Status.Certificates.PreviousSecret).To(Equal("t1-certs-previous"))
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: "daos-test", Name: "t1-certs"}, sec)).To(Succeed())
		ca := string(sec.Data["daosCA.crt"])
		before := f.count("system stop")
		reconcileWith(f)
		reconcileWith(f)
		Expect(f.count("system stop")).To(Equal(before), "approval consumed: no second rotation")
		Expect(getSys().Status.Upgrade.Phase).To(Equal(upgradeCompleted))
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: "daos-test", Name: "t1-certs"}, sec)).To(Succeed())
		Expect(string(sec.Data["daosCA.crt"])).To(Equal(ca))
	})

	It("refuses reintegrate while the rank cannot take it, and says what to do first (#30)", func() {
		f := &fakeDmg{script: map[string]*dmg.Result{"system query -v": {Done: true, Output: dmgMembersAdminExcluded}}}
		reconcileWith(f)
		Expect(getSys().Status.Formatted).To(BeTrue())

		By("an administratively excluded rank: DAOS refuses it, so we refuse it first")
		sys := getSys()
		sys.Annotations = map[string]string{daosv1alpha1.AnnotationRankOp: "reintegrate:1"}
		Expect(k8sClient.Update(ctx, sys)).To(Succeed())
		reconcileWith(f)
		op := getSys().Status.LastRankOp
		Expect(op.Succeeded).To(BeFalse())
		Expect(op.Message).To(ContainSubstring("administratively excluded"))
		Expect(op.Message).To(ContainSubstring("clear-exclude:1"))
		Expect(op.Message).To(ContainSubstring("restart"))
		Expect(f.count("system reintegrate --ranks=1")).To(BeZero(), "never sent to dmg")

		By("a rank whose engine is down: the drain would only time out")
		f.set("system query -v", &dmg.Result{Done: true, Output: dmgMembersAwait})
		reconcileWith(f)
		sys = getSys()
		sys.Annotations = map[string]string{daosv1alpha1.AnnotationRankOp: "reintegrate:1"}
		Expect(k8sClient.Update(ctx, sys)).To(Succeed())
		reconcileWith(f)
		Expect(getSys().Status.LastRankOp.Message).To(ContainSubstring("no running engine"))
		Expect(f.count("system reintegrate --ranks=1")).To(BeZero())

		By("a joined rank passes the gate and reaches dmg")
		f.set("system query -v", &dmg.Result{Done: true, Output: dmgMembers})
		reconcileWith(f)
		sys = getSys()
		sys.Annotations = map[string]string{daosv1alpha1.AnnotationRankOp: "reintegrate:1"}
		Expect(k8sClient.Update(ctx, sys)).To(Succeed())
		reconcileWith(f)
		Expect(f.count("system reintegrate --ranks=1")).To(Equal(1))
	})

	It("refuses to reintegrate ranks of an rd_fac 0 data_sync pool unless the loss is accepted for those ranks", func() {
		f := &fakeDmg{script: map[string]*dmg.Result{"system query -v": {Done: true, Output: dmgMembers},
			"system reintegrate --ranks=1": {Done: true, Output: `{"response": {"responses": [{"id": "kv", "results": [{"rank": 1, "errored": false, "msg": ""}]}]}, "error": null, "status": 0}`}}}
		reconcileWith(f)
		Expect(getSys().Status.Formatted).To(BeTrue())
		pool := &daosv1alpha1.DaosPool{ObjectMeta: metav1.ObjectMeta{Name: "rf0"},
			Spec: daosv1alpha1.DaosPoolSpec{SystemRef: sysName, Size: resource.MustParse("1Gi"), RedundancyFactor: new(int32(0))}}
		Expect(k8sClient.Create(ctx, pool)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, pool) })
		pool.Status.ReintegrationMode = "data_sync"
		Expect(k8sClient.Status().Update(ctx, pool)).To(Succeed())
		request := func(ann map[string]string) {
			sys := getSys()
			sys.Annotations = ann
			Expect(k8sClient.Update(ctx, sys)).To(Succeed())
			reconcileWith(f)
		}

		By("data_sync would empty rank 1 before rebuilding from copies that do not exist")
		request(map[string]string{daosv1alpha1.AnnotationRankOp: "reintegrate:1"})
		op := getSys().Status.LastRankOp
		Expect(op.Succeeded).To(BeFalse())
		Expect(op.Message).To(And(ContainSubstring("rf0 (reintegration data_sync)"), ContainSubstring("--discard-data")))
		Expect(f.count("system reintegrate --ranks=1")).To(BeZero(), "never sent to dmg")

		By("an acceptance for other ranks does not count")
		request(map[string]string{daosv1alpha1.AnnotationRankOp: "reintegrate:1", daosv1alpha1.AnnotationRankOpDiscardData: "2"})
		Expect(f.count("system reintegrate --ranks=1")).To(BeZero())

		By("an incremental pool is not emptied: no refusal")
		pool.Status.ReintegrationMode = "incremental"
		Expect(k8sClient.Status().Update(ctx, pool)).To(Succeed())
		request(map[string]string{daosv1alpha1.AnnotationRankOp: "reintegrate:1"})
		Expect(f.count("system reintegrate --ranks=1")).To(Equal(1))

		By("a pool whose spec chose data_sync accepted the loss when it was created: no refusal")
		pool.Spec.Properties = map[string]string{"reintegration": "data_sync"}
		Expect(k8sClient.Update(ctx, pool)).To(Succeed())
		pool.Status.ReintegrationMode = "data_sync"
		Expect(k8sClient.Status().Update(ctx, pool)).To(Succeed())
		request(map[string]string{daosv1alpha1.AnnotationRankOp: "reintegrate:1"})
		Expect(f.count("system reintegrate --ranks=1")).To(Equal(2))
		pool.Spec.Properties = nil
		Expect(k8sClient.Update(ctx, pool)).To(Succeed())

		By("data_sync with the loss accepted for rank 1: sent, and both annotations dropped")
		pool.Status.ReintegrationMode = "data_sync"
		Expect(k8sClient.Status().Update(ctx, pool)).To(Succeed())
		request(map[string]string{daosv1alpha1.AnnotationRankOp: "reintegrate:1", daosv1alpha1.AnnotationRankOpDiscardData: "1"})
		Expect(f.count("system reintegrate --ranks=1")).To(Equal(3))
		Expect(getSys().Status.LastRankOp.Succeeded).To(BeTrue())
		Expect(getSys().Annotations).NotTo(Or(HaveKey(daosv1alpha1.AnnotationRankOp), HaveKey(daosv1alpha1.AnnotationRankOpDiscardData)))
	})

	It("runs a requested rank operation once and reports each rank's result (#20)", func() {
		f := &fakeDmg{script: map[string]*dmg.Result{"system query -v": {Done: true, Output: dmgMembers}}}
		reconcileWith(f) // formatted = true after the membership query
		Expect(getSys().Status.Formatted).To(BeTrue())

		By("a bad request is refused with a message, never run")
		sys := getSys()
		sys.Annotations = map[string]string{daosv1alpha1.AnnotationRankOp: "evacuate:2"}
		Expect(k8sClient.Update(ctx, sys)).To(Succeed())
		reconcileWith(f)
		sys = getSys()
		Expect(sys.Status.LastRankOp.Succeeded).To(BeFalse())
		Expect(sys.Status.LastRankOp.Message).To(ContainSubstring("unknown operation"))
		Expect(sys.Annotations).NotTo(HaveKey(daosv1alpha1.AnnotationRankOp))
		Expect(f.count("system evacuate --ranks=2")).To(BeZero())
		sys.Annotations = map[string]string{daosv1alpha1.AnnotationRankOp: "drain:two"}
		Expect(k8sClient.Update(ctx, sys)).To(Succeed())
		reconcileWith(f)
		Expect(getSys().Status.LastRankOp.Message).To(ContainSubstring("is not a rank set"))

		By("drain:1 runs dmg system drain --ranks=1 and records the per-pool result")
		sys = getSys()
		sys.Annotations = map[string]string{daosv1alpha1.AnnotationRankOp: "drain:1"}
		Expect(k8sClient.Update(ctx, sys)).To(Succeed())
		reconcileWith(f) // job created, still running
		sys = getSys()
		Expect(sys.Status.LastRankOp.FinishedAt).To(BeNil())
		Expect(sys.Annotations).To(HaveKey(daosv1alpha1.AnnotationRankOp), "kept until the job finishes")
		f.set("system drain --ranks=1", &dmg.Result{Done: true, Output: `{"response": {"responses": [{"id": "kv", "results": [{"rank": 1, "errored": false, "msg": ""}]}]}, "error": null, "status": 0}`})
		reconcileWith(f)
		sys = getSys()
		Expect(sys.Status.LastRankOp.Op).To(Equal("drain"))
		Expect(sys.Status.LastRankOp.Ranks).To(Equal("1"))
		Expect(sys.Status.LastRankOp.Succeeded).To(BeTrue())
		Expect(sys.Status.LastRankOp.FinishedAt).NotTo(BeNil())
		Expect(sys.Annotations).NotTo(HaveKey(daosv1alpha1.AnnotationRankOp), "one-shot request")
		before := f.count("system drain --ranks=1")
		reconcileWith(f)
		Expect(f.count("system drain --ranks=1")).To(Equal(before), "not repeated")

		By("a rank that reports an error fails the request and says which rank")
		sys = getSys()
		sys.Annotations = map[string]string{daosv1alpha1.AnnotationRankOp: "exclude:0,1"}
		Expect(k8sClient.Update(ctx, sys)).To(Succeed())
		f.set("system exclude --ranks=0,1", &dmg.Result{Done: true, Output: `{"response": {"Results": [{"Rank": 0, "Errored": false, "Msg": "", "state": "adminexcluded"}, {"Rank": 1, "Errored": true, "Msg": "rank not found", "state": "unknown"}]}, "error": null, "status": 0}`})
		reconcileWith(f)
		sys = getSys()
		Expect(sys.Status.LastRankOp.Succeeded).To(BeFalse())
		Expect(sys.Status.LastRankOp.Message).To(ContainSubstring("rank 1: rank not found"))
		Expect(sys.Annotations).NotTo(HaveKey(daosv1alpha1.AnnotationRankOp))
	})

	It("retries a rank operation that never reached the management service, then gives up honestly (#9)", func() {
		f := &fakeDmg{script: map[string]*dmg.Result{"system query -v": {Done: true, Output: dmgMembers}}}
		reconcileWith(f)
		Expect(getSys().Status.Formatted).To(BeTrue())

		By("MS unreachable: the request is kept and retried, not recorded as finished")
		f.set("system clear-exclude --ranks=0", &dmg.Result{Done: true, ExitCode: 1, Output: dmgUnreachable})
		sys := getSys()
		sys.Annotations = map[string]string{daosv1alpha1.AnnotationRankOp: "clear-exclude:0"}
		Expect(k8sClient.Update(ctx, sys)).To(Succeed())
		reconcileWith(f)
		sys = getSys()
		Expect(sys.Annotations).To(HaveKey(daosv1alpha1.AnnotationRankOp), "kept for a retry")
		Expect(sys.Status.LastRankOp.FinishedAt).To(BeNil())
		Expect(sys.Status.LastRankOp.Message).To(ContainSubstring("retrying"))
		first := sys.Status.LastRankOp.RequestedAt

		By("the retry succeeds once the management service answers")
		f.set("system clear-exclude --ranks=0", &dmg.Result{Done: true, Output: `{"response": {"Results": [{"Rank": 0, "Errored": false, "Msg": "", "state": "excluded"}]}, "error": null, "status": 0}`})
		reconcileWith(f)
		sys = getSys()
		Expect(f.count("system clear-exclude --ranks=0")).To(Equal(2))
		Expect(sys.Status.LastRankOp.Succeeded).To(BeTrue())
		Expect(sys.Status.LastRankOp.RequestedAt.Time).To(BeTemporally("==", first.Time), "the original request time is kept")
		Expect(sys.Annotations).NotTo(HaveKey(daosv1alpha1.AnnotationRankOp))

		By("past the retry window the failure is recorded and the request dropped")
		saved := rankOpRetryWindow
		DeferCleanup(func() { rankOpRetryWindow = saved })
		f.set("system exclude --ranks=1", &dmg.Result{Done: true, ExitCode: 1, Output: dmgUnreachable})
		sys.Annotations = map[string]string{daosv1alpha1.AnnotationRankOp: "exclude:1"}
		Expect(k8sClient.Update(ctx, sys)).To(Succeed())
		reconcileWith(f)
		Expect(getSys().Status.LastRankOp.FinishedAt).To(BeNil())
		rankOpRetryWindow = 0
		reconcileWith(f)
		sys = getSys()
		Expect(sys.Status.LastRankOp.Succeeded).To(BeFalse())
		Expect(sys.Status.LastRankOp.FinishedAt).NotTo(BeNil())
		Expect(sys.Status.LastRankOp.Message).To(ContainSubstring("unable to contact the DAOS Management Service"))
		Expect(sys.Annotations).NotTo(HaveKey(daosv1alpha1.AnnotationRankOp))
	})

	It("treats a drain or reintegrate with no pool on the ranks as done, not failed (#14)", func() {
		f := &fakeDmg{script: map[string]*dmg.Result{"system query -v": {Done: true, Output: dmgMembers}}}
		reconcileWith(f)
		f.set("system reintegrate --ranks=0", &dmg.Result{Done: true, ExitCode: 1,
			Output: `{"response": null, "error": "no pool-ranks found to operate on with request params", "status": -1}`})
		sys := getSys()
		sys.Annotations = map[string]string{daosv1alpha1.AnnotationRankOp: "reintegrate:0"}
		Expect(k8sClient.Update(ctx, sys)).To(Succeed())
		reconcileWith(f)
		sys = getSys()
		Expect(sys.Status.LastRankOp.Succeeded).To(BeTrue())
		Expect(sys.Status.LastRankOp.Message).To(ContainSubstring("nothing to do"))
		Expect(sys.Annotations).NotTo(HaveKey(daosv1alpha1.AnnotationRankOp))
	})

	It("attaches to a DAOS system run elsewhere without managing servers (#22)", func() {
		f := &fakeDmg{script: map[string]*dmg.Result{"system query -v": {Done: true, Output: dmgMembers}}}
		sys := getSys()
		sys.Spec.ExternalMsReplicas = []string{"10.9.9.1", "10.9.9.2"}
		sys.Spec.ClientAgent = daosv1alpha1.ClientAgentSpec{Enabled: true}
		Expect(k8sClient.Update(ctx, sys)).To(Succeed())
		reconcileWith(f)
		sys = getSys()

		By("client and admin configuration point at the given management service")
		cm := &corev1.ConfigMap{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: "daos-test", Name: "t1-agent"}, cm)).To(Succeed())
		Expect(cm.Data["daos_agent.yml"]).To(ContainSubstring("access_points:\n  - 10.9.9.1\n  - 10.9.9.2"))
		// the system restarts out of our sight: its agents must refetch attach info
		Expect(cm.Data["daos_agent.yml"]).To(ContainSubstring(fmt.Sprintf("cache_expiration: %d\n", render.ExternalAgentCacheMinutes)))
		// ...including the node agents, whose pods mount it under a name of its own
		ds := &appsv1.DaemonSet{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: "daos-test", Name: "t1-agent"}, ds)).To(Succeed())
		Expect(agentConfigOf(ctx, ds).Data).To(Equal(cm.Data))
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: "daos-test", Name: "t1-control"}, cm)).To(Succeed())
		Expect(cm.Data["daos_control.yml"]).To(ContainSubstring("hostlist:\n  - 10.9.9.1\n  - 10.9.9.2"))
		Expect(cond(sys, daosv1alpha1.ConditionConfigRendered).Reason).To(Equal("ExternalClientConfig"))

		By("nothing that belongs to a system we run is created")
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: "daos-test", Name: "t1-server-n1"}, &appsv1.StatefulSet{})).NotTo(Succeed())
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: "daos-test", Name: "t1-hostprep"}, &appsv1.DaemonSet{})).NotTo(Succeed())
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: "daos-test", Name: "t1-metrics"}, &corev1.Service{})).NotTo(Succeed())
		for _, c := range []string{daosv1alpha1.ConditionServersReady, daosv1alpha1.ConditionTelemetry, daosv1alpha1.ConditionUpgrading, daosv1alpha1.ConditionCertificates} {
			Expect(cond(sys, c).Reason).To(Equal("External"), c)
		}

		By("membership is mirrored and Ready follows it")
		Expect(cond(sys, daosv1alpha1.ConditionFormatted).Reason).NotTo(Equal("NoServers"), "an external system has no server pods by design")
		Expect(sys.Status.Formatted).To(BeTrue())
		Expect(sys.Status.RanksJoined).To(Equal(int32(2)))
		Expect(cond(sys, daosv1alpha1.ConditionReady).Status).To(Equal(metav1.ConditionTrue))

		By("a format approval on someone else's system is refused and dropped")
		sys.Annotations = map[string]string{daosv1alpha1.AnnotationFormatApproved: "true"}
		Expect(k8sClient.Update(ctx, sys)).To(Succeed())
		reconcileWith(f)
		sys = getSys()
		Expect(sys.Annotations).NotTo(HaveKey(daosv1alpha1.AnnotationFormatApproved))
		Expect(f.count("storage format")).To(BeZero())

		By("rank operations still work, because they are just dmg")
		sys.Annotations = map[string]string{daosv1alpha1.AnnotationRankOp: "drain:1"}
		Expect(k8sClient.Update(ctx, sys)).To(Succeed())
		f.set("system drain --ranks=1", &dmg.Result{Done: true, Output: `{"response": {"responses": [{"id": "kv", "results": [{"rank": 1, "errored": false, "msg": ""}]}]}, "error": null, "status": 0}`})
		reconcileWith(f)
		reconcileWith(f)
		Expect(getSys().Status.LastRankOp.Succeeded).To(BeTrue())

		By("a moved management service reaches the node agents as a new config version")
		sys = getSys()
		old := agentConfigOf(ctx, ds).Name
		sys.Spec.ExternalMsReplicas = []string{"10.9.9.3"}
		Expect(k8sClient.Update(ctx, sys)).To(Succeed())
		reconcileWith(f)
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: "daos-test", Name: "t1-agent"}, ds)).To(Succeed())
		moved := agentConfigOf(ctx, ds)
		Expect(moved.Name).NotTo(Equal(old))
		Expect(moved.Data["daos_agent.yml"]).To(ContainSubstring("access_points:\n  - 10.9.9.3\n"))
		Expect(moved.Data["daos_agent.yml"]).To(ContainSubstring(fmt.Sprintf("cache_expiration: %d\n", render.ExternalAgentCacheMinutes)))
	})

	It("gives every agent the client user map, for account UIDs the agent cannot resolve (#40)", func() {
		f := &fakeDmg{script: map[string]*dmg.Result{"system query -v": {Done: true, Output: dmgMembers}}}
		sys := getSys()
		sys.Spec.ClientAgent = daosv1alpha1.ClientAgentSpec{Enabled: true}
		sys.Spec.Client.ClientUserMap = map[string]daosv1alpha1.MappedClientUser{
			"default": {User: "nobody", Group: "nobody"},
			"1001":    {User: "alice", Group: "hpc", Groups: []string{"proj-a"}},
		}
		Expect(k8sClient.Update(ctx, sys)).To(Succeed())
		reconcileWith(f)

		cm := &corev1.ConfigMap{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: "daos-test", Name: "t1-agent"}, cm)).To(Succeed())
		Expect(cm.Data["daos_agent.yml"]).To(ContainSubstring("credential_config:\n  client_user_map:\n" +
			"    \"1001\":\n      user: \"alice\"\n      group: \"hpc\"\n      groups:\n        - \"proj-a\"\n" +
			"    \"default\":\n      user: \"nobody\"\n      group: \"nobody\"\n"))
		// the node agents get it too, as a new config version
		ds := &appsv1.DaemonSet{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: "daos-test", Name: "t1-agent"}, ds)).To(Succeed())
		withMap := agentConfigOf(ctx, ds)
		Expect(withMap.Data).To(Equal(cm.Data))

		By("dropping the map removes the block and rolls the node agents again")
		sys = getSys()
		sys.Spec.Client.ClientUserMap = nil
		Expect(k8sClient.Update(ctx, sys)).To(Succeed())
		reconcileWith(f)
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: "daos-test", Name: "t1-agent"}, cm)).To(Succeed())
		Expect(cm.Data["daos_agent.yml"]).NotTo(ContainSubstring("credential_config"))
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: "daos-test", Name: "t1-agent"}, ds)).To(Succeed())
		Expect(agentConfigOf(ctx, ds).Name).NotTo(Equal(withMap.Name))
	})

	It("refuses a client user map key that is neither a UID nor default (#40)", func() {
		sys := getSys()
		sys.Spec.Client.ClientUserMap = map[string]daosv1alpha1.MappedClientUser{"alice": {User: "alice", Group: "hpc"}}
		err := k8sClient.Update(ctx, sys)
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("decimal UID"))
		sys = getSys()
		sys.Spec.Client.ClientUserMap = map[string]daosv1alpha1.MappedClientUser{"1001": {User: "alice"}}
		Expect(k8sClient.Update(ctx, sys)).NotTo(Succeed(), "group is required")
	})

	It("renders a test-bed engine without SPDK and on the configured control port (#23)", func() {
		sys := getSys()
		sys.Spec.ControlPort = 10101
		sys.Spec.NrHugepages = new(int32(0))
		sys.Spec.SystemRamReservedGiB = 2
		sys.Spec.Provider = "ofi+tcp"
		sys.Spec.Engines = []daosv1alpha1.EngineSpec{{Targets: 2, Helpers: new(int32(0)), ScmSizeGiB: 4,
			BdevClass: "file", BdevSizeGiB: 20, BdevList: []string{"/var/daos/bdev0"}, FabricIface: "ens18"}}
		Expect(k8sClient.Update(ctx, sys)).To(Succeed())
		reconcileOnce()
		cm := &corev1.ConfigMap{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: "daos-test", Name: "t1-server-n1"}, cm)).To(Succeed())
		yml := cm.Data["daos_server.yml"]
		for _, want := range []string{"port: 10101", "nr_hugepages: 0", "system_ram_reserved: 2", "class: file", "bdev_size: 20", "provider: ofi+tcp"} {
			Expect(yml).To(ContainSubstring(want))
		}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: "daos-test", Name: "t1-agent"}, cm)).To(Succeed())
		Expect(cm.Data["daos_agent.yml"]).To(ContainSubstring("port: 10101"), "agent must use the same control port")
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: "daos-test", Name: "t1-control"}, cm)).To(Succeed())
		Expect(cm.Data["daos_control.yml"]).To(ContainSubstring("port: 10101"))
		sts := &appsv1.StatefulSet{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: "daos-test", Name: "t1-server-n1"}, sts)).To(Succeed())
		Expect(sts.Spec.Template.Spec.Containers[0].Ports[0].ContainerPort).To(Equal(int32(10101)))
		Expect(sts.Spec.Template.Spec.Containers[0].ReadinessProbe.TCPSocket.Port.IntValue()).To(Equal(10101))
		hp := sts.Spec.Template.Spec.Containers[0].Resources.Limits[corev1.ResourceName("hugepages-2Mi")]
		Expect(hp.IsZero()).To(BeTrue(), "no hugepages requested when nrHugepages is 0")

		By("the pod's hugetlb limit can be set independently of what DAOS allocates")
		sys = getSys()
		q := resource.MustParse("1Gi")
		sys.Spec.Server.HugepagesRequest = &q
		Expect(k8sClient.Update(ctx, sys)).To(Succeed())
		reconcileOnce()
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: "daos-test", Name: "t1-server-n1"}, sts)).To(Succeed())
		hp = sts.Spec.Template.Spec.Containers[0].Resources.Limits[corev1.ResourceName("hugepages-2Mi")]
		Expect(hp.String()).To(Equal("1Gi"))
		cm2 := &corev1.ConfigMap{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: "daos-test", Name: "t1-server-n1"}, cm2)).To(Succeed())
		Expect(cm2.Data["daos_server.yml"]).To(ContainSubstring("nr_hugepages: 0"), "DAOS still must not touch the host pool")
	})

	It("removes server workloads only when spec.server.enabled is set to false", func() {
		reconcileOnce()
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: "daos-test", Name: "t1-server-n1"}, &appsv1.StatefulSet{})).To(Succeed())
		sys := &daosv1alpha1.DaosSystem{}
		Expect(k8sClient.Get(ctx, nn, sys)).To(Succeed())
		f := false
		sys.Spec.Server.Enabled = &f
		Expect(k8sClient.Update(ctx, sys)).To(Succeed())
		// the node lost its facts in the meantime (hostprep rewrote them): the workload must still go
		n1 := &corev1.Node{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: "n1"}, n1)).To(Succeed())
		n1.Annotations = map[string]string{}
		Expect(k8sClient.Update(ctx, n1)).To(Succeed())
		reconcileOnce()
		err := k8sClient.Get(ctx, types.NamespacedName{Namespace: "daos-test", Name: "t1-server-n1"}, &appsv1.StatefulSet{})
		Expect(err).To(HaveOccurred())
		Expect(k8sClient.Get(ctx, nn, sys)).To(Succeed())
		Expect(meta.FindStatusCondition(sys.Status.Conditions, daosv1alpha1.ConditionServersReady).Reason).To(Equal("Disabled"))
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: "daos-test", Name: "t1-server-n1"}, &corev1.ConfigMap{})).To(Succeed(), "config stays")
	})

	It("removes the DaemonSet when hostPrep is disabled", func() {
		reconcileOnce()
		sys := &daosv1alpha1.DaosSystem{}
		Expect(k8sClient.Get(ctx, nn, sys)).To(Succeed())
		f := false
		sys.Spec.HostPrep.Enabled = &f
		Expect(k8sClient.Update(ctx, sys)).To(Succeed())
		reconcileOnce()
		err := k8sClient.Get(ctx, types.NamespacedName{Namespace: "daos-test", Name: "t1-hostprep"}, &appsv1.DaemonSet{})
		Expect(err).To(HaveOccurred())
	})

	It("excludes nodes that share a physical drive and says so", func() {
		n2 := &corev1.Node{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: "n2"}, n2)).To(Succeed())
		n2.Annotations[daosv1alpha1.AnnotationBdevDSN] = "0000:03:00.0=DSN1" // same serial as n1's first drive
		Expect(k8sClient.Update(ctx, n2)).To(Succeed())
		reconcileOnce()
		sys := &daosv1alpha1.DaosSystem{}
		Expect(k8sClient.Get(ctx, nn, sys)).To(Succeed())
		c := meta.FindStatusCondition(sys.Status.Conditions, daosv1alpha1.ConditionDriveConflict)
		Expect(c).NotTo(BeNil())
		Expect(c.Status).To(Equal(metav1.ConditionTrue))
		Expect(c.Message).To(ContainSubstring("DSN1 on n1+n2"))
		for _, n := range []string{"n1", "n2"} {
			err := k8sClient.Get(ctx, types.NamespacedName{Namespace: "daos-test", Name: "t1-server-" + n}, &corev1.ConfigMap{})
			Expect(err).To(HaveOccurred(), "conflicting node %s must not be rendered", n)
		}
		// n3 has no facts, n1/n2 conflict -> nobody can host the MS replica
		Expect(meta.IsStatusConditionFalse(sys.Status.Conditions, daosv1alpha1.ConditionConfigRendered)).To(BeTrue())
	})
})
