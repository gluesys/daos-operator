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
	"path"
	"slices"
	"sort"
	"strings"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	daosv1alpha1 "github.com/gluesys/daos-operator/api/v1alpha1"
	"github.com/gluesys/daos-operator/internal/hostprep"
	"github.com/gluesys/daos-operator/internal/render"
)

// Server workloads (#9): one StatefulSet per rendered node.
//
// Why a StatefulSet with replicas=1 per node instead of one StatefulSet or a
// DaemonSet for the whole system:
//   - a rank belongs to the node that holds its NVMe and control_metadata; the
//     pod must never move, so the workload is pinned with a required nodeAffinity
//     and the data lives on that node (hostPath, ADR-002);
//   - the per-node daos_server.yml differs (fabric_iface, bdev_list), so each
//     workload mounts its own ConfigMap;
//   - StatefulSet gives at-most-one semantics for the pod (no two engines on the
//     same superblock during a rollout) and updateStrategy OnDelete keeps image
//     or config changes from restarting engines behind the operator's back --
//     the upgrade procedure (ADR-003) does that step by step.
//
// The operator only creates and updates these workloads. It removes one only
// when spec.server.enabled is set to false by a human or when the DaosSystem is
// deleted (owner GC). Nodes that later lose facts or leave the selector keep
// their workload until the rank-exclusion procedure (#10+) exists: stopping an
// engine automatically is exactly the kind of surprise these ADRs forbid.

const (
	serverContainer = "daos-server"
	// bdevLayoutContainer stops the pod when control_metadata was formatted for other bdevs
	bdevLayoutContainer = "bdev-layout-check"
	serverGracePeriod   = int64(120)
	// serverMemoryOverheadGiB is added to the tmpfs total for the engine's own RSS
	// (SPDK, xstreams, RPC buffers). Users override via spec.server.resources.
	serverMemoryOverheadGiB = 2
)

// +kubebuilder:rbac:groups=apps,resources=statefulsets,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups="",resources=pods,verbs=get;list;watch

func serverEnabled(sys *daosv1alpha1.DaosSystem) bool {
	return sys.Spec.Server.Enabled == nil || *sys.Spec.Server.Enabled
}

func serverWorkloadName(sys *daosv1alpha1.DaosSystem, node string) string {
	return fmt.Sprintf("%s-server-%s", sys.Name, node)
}

// bdevLayoutHint is what to do when the node's control_metadata was formatted for other bdevs.
const bdevLayoutHint = "daos_server would start the engines on the bdevs of that earlier format: they die " +
	"(No available SPDK bdevs) while their ranks still read joined. Either put the earlier storage layout " +
	"back in spec.engines, or remove the system and clear /var/daos/<system> (spec.server.dataHostPath) on " +
	"this node before installing again (that erases its pools), then approve the format"

// engineBdevLayouts is what each engine's daos_nvme.conf must describe for daos_server to
// open its bdevs; an engine without bdevs, or with tiers of both kinds, is left out.
func engineBdevLayouts(engines []render.Engine) map[int]hostprep.BdevLayout {
	kindOf := func(class string) string {
		switch class {
		case "nvme":
			return "nvme"
		case "kdev", "file":
			return "aio"
		}
		return ""
	}
	out := map[int]hostprep.BdevLayout{}
	for _, e := range engines {
		tiers := e.Tiers
		if len(tiers) == 0 {
			tiers = []render.Tier{{Class: e.BdevClass, Bdevs: e.Bdevs}}
		}
		var l hostprep.BdevLayout
		for _, t := range tiers {
			k := kindOf(t.Class)
			if k == "" || (l.Kind != "" && l.Kind != k) {
				l = hostprep.BdevLayout{}
				break
			}
			l.Kind = k
			l.Devices = append(l.Devices, t.Bdevs...)
		}
		if l.Kind != "" && len(l.Devices) > 0 {
			sort.Strings(l.Devices)
			out[e.Index] = l
		}
	}
	return out
}

// serverHostPaths returns the node directories for data and logs.
func serverHostPaths(sys *daosv1alpha1.DaosSystem) (data, logs string) {
	data, logs = sys.Spec.Server.DataHostPath, sys.Spec.Server.LogHostPath
	if data == "" {
		data = path.Join("/var/daos", sys.Name)
	}
	if logs == "" {
		logs = path.Join("/var/log/daos", sys.Name)
	}
	return data, logs
}

// serverResources computes what the scheduler must know about an engine pod:
// tmpfs (class: ram) pages are charged to the pod, hugepages back SPDK.
func serverResources(sys *daosv1alpha1.DaosSystem, engines []render.Engine) corev1.ResourceRequirements {
	if sys.Spec.Server.Resources != nil {
		return *sys.Spec.Server.Resources
	}
	var scm, cpu int64
	for _, e := range engines {
		scm += int64(e.ScmSizeGiB)
		cpu += int64(e.Targets) + int64(e.Helpers) + 1
	}
	mem := resource.MustParse(fmt.Sprintf("%dGi", scm+serverMemoryOverheadGiB))
	req := corev1.ResourceList{corev1.ResourceCPU: *resource.NewQuantity(cpu, resource.DecimalSI), corev1.ResourceMemory: mem}
	lim := corev1.ResourceList{}
	if hp, ok := hugepagesQuantity(sys); ok {
		req["hugepages-2Mi"] = hp
		lim["hugepages-2Mi"] = hp // hugepages request must equal limit
	}
	return corev1.ResourceRequirements{Requests: req, Limits: lim}
}

// hugepagesQuantity is what the pod may use: spec.server.hugepagesRequest when
// set, otherwise nrHugepages * 2Mi. Zero means no hugetlb limit is declared.
func hugepagesQuantity(sys *daosv1alpha1.DaosSystem) (resource.Quantity, bool) {
	if q := sys.Spec.Server.HugepagesRequest; q != nil {
		if q.IsZero() {
			return resource.Quantity{}, false
		}
		return *q, true
	}
	if n := hugepagesOf(sys); n > 0 {
		return resource.MustParse(fmt.Sprintf("%dMi", int64(n)*2)), true
	}
	return resource.Quantity{}, false
}

// annServerControlAddr on a server StatefulSet records the control addresses its node has
// had, comma separated, oldest first. A rank is known by an address only, and once the node
// leaves the selector this is what still ties the rank to a server workload left behind
// (leftoverServers). A changed address is added, not swapped in: the StatefulSet updates
// OnDelete, so its engine may still be registered under the old one.
const annServerControlAddr = "daos.gluesys.com/control-addr"

// maxRecordedAddrs bounds annServerControlAddr; the oldest addresses drop off first.
const maxRecordedAddrs = 8

// recordedAddrs is the addresses annServerControlAddr holds.
func recordedAddrs(ann map[string]string) []string {
	var out []string
	for _, a := range strings.Split(ann[annServerControlAddr], ",") {
		if a = strings.TrimSpace(a); a != "" {
			out = append(out, a)
		}
	}
	return out
}

// recordAddr adds addr to the addresses in annServerControlAddr, keeping the newest
// maxRecordedAddrs.
func recordAddr(ann map[string]string, addr string) string {
	addrs := recordedAddrs(ann)
	if !slices.Contains(addrs, addr) {
		addrs = append(addrs, addr)
	}
	if len(addrs) > maxRecordedAddrs {
		addrs = addrs[len(addrs)-maxRecordedAddrs:]
	}
	return strings.Join(addrs, ",")
}

// ensureServer creates or updates the pinned StatefulSet for one node.
func (r *DaosSystemReconciler) ensureServer(ctx context.Context, sys *daosv1alpha1.DaosSystem, ns, node, controlAddr, configMap string, engines []render.Engine, certsSecret string) error {
	name := serverWorkloadName(sys, node)
	if !serverEnabled(sys) {
		sts := &appsv1.StatefulSet{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns}}
		return client.IgnoreNotFound(r.Delete(ctx, sts))
	}
	dataPath, logPath := serverHostPaths(sys)
	grace := ptr.To(serverGracePeriod)
	if sys.Spec.Server.TerminationGracePeriodSeconds != nil {
		grace = sys.Spec.Server.TerminationGracePeriodSeconds
	}
	labels := map[string]string{"app.kubernetes.io/name": "daos-server", "app.kubernetes.io/managed-by": "daos-operator",
		daosv1alpha1.LabelSystem: sys.Name, daosv1alpha1.LabelNode: node, daosv1alpha1.LabelRole: "server"}
	dirCreate := corev1.HostPathDirectoryOrCreate
	dir := corev1.HostPathDirectory
	hostVol := func(name, p string, t *corev1.HostPathType) corev1.Volume {
		return corev1.Volume{Name: name, VolumeSource: corev1.VolumeSource{HostPath: &corev1.HostPathVolumeSource{Path: p, Type: t}}}
	}
	var ports []corev1.ContainerPort
	ports = append(ports, corev1.ContainerPort{Name: "control", ContainerPort: controlPortOf(sys), Protocol: corev1.ProtocolTCP})
	for _, e := range engines {
		ports = append(ports, corev1.ContainerPort{Name: fmt.Sprintf("fabric%d", e.Index), ContainerPort: e.FabricPort, Protocol: corev1.ProtocolTCP})
	}

	sts := &appsv1.StatefulSet{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns}}
	_, err := controllerutil.CreateOrUpdate(ctx, r.Client, sts, func() error {
		labelManaged(&sts.ObjectMeta, sys, node)
		if controlAddr != "" {
			if sts.Annotations == nil {
				sts.Annotations = map[string]string{}
			}
			sts.Annotations[annServerControlAddr] = recordAddr(sts.Annotations, controlAddr)
		}
		sts.Spec.Replicas = ptr.To(int32(1))
		sts.Spec.ServiceName = sys.Name + "-server"
		sts.Spec.Selector = &metav1.LabelSelector{MatchLabels: map[string]string{daosv1alpha1.LabelSystem: sys.Name, daosv1alpha1.LabelNode: node, daosv1alpha1.LabelRole: "server"}}
		// never restart an engine because a manifest changed; ADR-003 sequences that
		sts.Spec.UpdateStrategy = appsv1.StatefulSetUpdateStrategy{Type: appsv1.OnDeleteStatefulSetStrategyType}
		sts.Spec.PodManagementPolicy = appsv1.OrderedReadyPodManagement
		sts.Spec.Template.ObjectMeta.Labels = labels
		pod := &sts.Spec.Template.Spec
		pod.HostNetwork = true
		pod.DNSPolicy = corev1.DNSClusterFirstWithHostNet
		pod.TerminationGracePeriodSeconds = grace
		pod.Tolerations = sys.Spec.Tolerations
		pod.ImagePullSecrets = sys.Spec.ImagePullSecrets
		pod.PriorityClassName = "system-node-critical"
		pod.Affinity = &corev1.Affinity{NodeAffinity: &corev1.NodeAffinity{
			RequiredDuringSchedulingIgnoredDuringExecution: &corev1.NodeSelector{NodeSelectorTerms: []corev1.NodeSelectorTerm{{
				MatchFields: []corev1.NodeSelectorRequirement{{Key: "metadata.name", Operator: corev1.NodeSelectorOpIn, Values: []string{node}}}}}}}}
		pod.Volumes = []corev1.Volume{
			{Name: "config", VolumeSource: corev1.VolumeSource{ConfigMap: &corev1.ConfigMapVolumeSource{
				LocalObjectReference: corev1.LocalObjectReference{Name: configMap}}}},
			hostVol("data", dataPath, &dirCreate),
			hostVol("logs", logPath, &dirCreate),
			// SPDK: hugetlbfs, VFIO/uio device nodes and the PCI/NUMA topology. /dev and /sys are
			// mounted whole because uio_pci_generic (testbeds) needs /dev/uio* and daos_server
			// binds devices through /sys/bus/pci at start.
			hostVol("hugepages", "/dev/hugepages", &dirCreate),
			hostVol("dev", "/dev", &dir),
			hostVol("sys", "/sys", &dir),
			// SPDK setup.sh modprobes uio_pci_generic/vfio-pci when binding NVMe and, under set -e,
			// silently gives up without the host module tree: the drives stay on the kernel nvme
			// driver and format fails with "NVMe SSDs not found" (2026-10-02, exaci5-3a)
			hostVol("modules", "/lib/modules", &dir),
			// daos_server puts its dRPC socket here and refuses to start if the
			// directory is missing; it must not survive a restart either
			{Name: "runsock", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}},
		}
		if certsSecret != "" {
			pod.Volumes = append(pod.Volumes, certsVolume(certsSecret, serverCertFiles()))
		}
		mounts := []corev1.VolumeMount{
			{Name: "config", MountPath: "/etc/daos/daos_server.yml", SubPath: keyServerYML, ReadOnly: true},
			{Name: "data", MountPath: "/var/daos"},
			{Name: "logs", MountPath: "/var/log/daos"},
			{Name: "hugepages", MountPath: "/dev/hugepages"},
			{Name: "dev", MountPath: "/dev"},
			{Name: "sys", MountPath: "/sys"},
			{Name: "modules", MountPath: "/lib/modules", ReadOnly: true},
			{Name: "runsock", MountPath: "/var/run/daos_server"},
		}
		if certsSecret != "" {
			mounts = append(mounts, corev1.VolumeMount{Name: "certs", MountPath: certsMountPath, ReadOnly: true})
		}
		// control_metadata outlives helm uninstall, and daos_server keeps the bdev config of the
		// format it holds (#38): check it before daos_server starts
		pod.InitContainers = nil
		if l := engineBdevLayouts(engines); len(l) > 0 {
			pod.InitContainers = []corev1.Container{{
				Name:                     bdevLayoutContainer,
				Image:                    hostPrepImage(sys),
				ImagePullPolicy:          corev1.PullIfNotPresent,
				Command:                  []string{"/usr/local/bin/hostprep"},
				Args:                     []string{"-check-bdev-layout", hostprep.FormatBdevLayouts(l), "-control-metadata", "/var/daos/control_metadata"},
				TerminationMessagePolicy: corev1.TerminationMessageFallbackToLogsOnError,
				VolumeMounts:             []corev1.VolumeMount{{Name: "data", MountPath: "/var/daos", ReadOnly: true}},
			}}
		}
		pod.Containers = []corev1.Container{{
			Name: serverContainer,
			// a daos_server that exits at start leaves its error here for ServersReady
			TerminationMessagePolicy: corev1.TerminationMessageFallbackToLogsOnError,
			Image:                    sys.Spec.Images.Server,
			ImagePullPolicy:          corev1.PullIfNotPresent,
			// entrypoint sees an uncommented engines: block and skips env rendering
			Ports:           ports,
			SecurityContext: &corev1.SecurityContext{Privileged: ptr.To(true)},
			Resources:       serverResources(sys, engines),
			VolumeMounts:    mounts,
			// the control plane listens as soon as daos_server is up, before format;
			// no liveness probe: a slow engine must never be killed by a probe; an engine
			// that died is started again by the operator (daossystem_enginerestart.go)
			ReadinessProbe: &corev1.Probe{
				ProbeHandler:        corev1.ProbeHandler{TCPSocket: &corev1.TCPSocketAction{Port: intstr.FromInt32(controlPortOf(sys))}},
				InitialDelaySeconds: 10, PeriodSeconds: 10, FailureThreshold: 3,
			},
		}}
		return controllerutil.SetControllerReference(sys, sts, r.Scheme)
	})
	return err
}

// serverReady reports whether the node's server pod is Ready.
func (r *DaosSystemReconciler) serverReady(ctx context.Context, sys *daosv1alpha1.DaosSystem, ns, node string) (bool, string) {
	sts := &appsv1.StatefulSet{}
	if err := r.Get(ctx, types.NamespacedName{Namespace: ns, Name: serverWorkloadName(sys, node)}, sts); err != nil {
		return false, "server workload not found"
	}
	if sts.Status.ReadyReplicas >= 1 {
		return true, ""
	}
	pods := &corev1.PodList{}
	if err := r.List(ctx, pods, client.InNamespace(ns), client.MatchingLabels(sts.Spec.Selector.MatchLabels)); err != nil || len(pods.Items) == 0 {
		return false, "server pod not scheduled"
	}
	return false, podNotReadyMessage(pods.Items[0])
}

const (
	thpHint = "set spec.hostPrep.disableTHP: true or transparent_hugepage=never on the storage nodes"
	// the kubelet reads the hugepage count only when it starts (moon, 2026-11-13)
	hugepagesHint = "if vm.nr_hugepages was raised after the kubelet started, restart the kubelet on the storage nodes: " +
		"it counts hugepages only at start (the node's daos.gluesys.com/hostprep-status warns when they differ)"
)

// podNotReadyMessage says why a server pod is not ready and, when daos_server exited, why it
// did: the first error line it left in the termination message (the container uses
// FallbackToLogsOnError). Without it a THP, RAM or bdev-space failure showed only as
// "CrashLoopBackOff" and the cause was in the pod log (CI cluster, 2026-10-04).
func podNotReadyMessage(p corev1.Pod) string {
	for _, cs := range p.Status.InitContainerStatuses {
		if cs.Name != bdevLayoutContainer || cs.Ready {
			continue
		}
		t := cs.State.Terminated
		if t != nil && t.ExitCode == 0 {
			continue
		}
		if t == nil {
			t = cs.LastTerminationState.Terminated
		}
		if t != nil && t.ExitCode != 0 {
			return fmt.Sprintf("server pod %s: storage layout changed: %s; %s", p.Name, clip(strings.TrimSpace(t.Message)), bdevLayoutHint)
		}
	}
	for _, cs := range p.Status.ContainerStatuses {
		cause := ""
		if t := cs.State.Terminated; t != nil {
			cause = crashCause(t.Message)
		} else if t := cs.LastTerminationState.Terminated; t != nil {
			cause = crashCause(t.Message)
		}
		var msg string
		switch {
		case cs.State.Waiting != nil:
			msg = fmt.Sprintf("server pod %s: %s", p.Name, cs.State.Waiting.Reason)
		case cs.State.Terminated != nil:
			msg = fmt.Sprintf("server pod %s: exited %d (%s)", p.Name, cs.State.Terminated.ExitCode, cs.State.Terminated.Reason)
		default:
			continue
		}
		if cause != "" {
			msg += ": " + cause
			// by its text: the fault code moved between DAOS releases (623 in 2.8.0, 624 in 2.8.2)
			if strings.Contains(cause, "transparent hugepage (THP) enabled") {
				msg += "; " + thpHint
			}
		}
		return msg
	}
	// not placed: the scheduler's reason (e.g. Insufficient hugepages-2Mi) is all there is
	for _, c := range p.Status.Conditions {
		if c.Type == corev1.PodScheduled && c.Status == corev1.ConditionFalse && c.Message != "" {
			msg := fmt.Sprintf("server pod %s: %s: %s", p.Name, c.Reason, clip(c.Message))
			if strings.Contains(c.Message, "Insufficient hugepages-2Mi") {
				msg += "; " + hugepagesHint
			}
			return msg
		}
	}
	return fmt.Sprintf("server pod %s: %s, not ready", p.Name, p.Status.Phase)
}

// crashCause picks the line that explains why daos_server exited: a DAOS fault ("code = N
// description = ...", printed before its resolution) if there is one, else the first "ERROR:"
// line that is not the syslog noise every daos_server in a pod prints, else the last line;
// at most 240 characters.
func crashCause(msg string) string {
	var firstErr, last string
	for _, l := range strings.Split(msg, "\n") {
		l = strings.TrimSpace(l)
		if l == "" {
			continue
		}
		last = l
		if strings.Contains(l, "code = ") && strings.Contains(l, "description = ") {
			return clip(l)
		}
		if firstErr == "" && strings.HasPrefix(l, "ERROR:") && !strings.Contains(l, "failed to create syslogger") {
			firstErr = l
		}
	}
	if firstErr != "" {
		return clip(firstErr)
	}
	return clip(last)
}

func clip(s string) string {
	if r := []rune(s); len(r) > 240 {
		return string(r[:240]) + "…"
	}
	return s
}
