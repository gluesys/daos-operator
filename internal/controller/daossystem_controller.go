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
	"sort"
	"strings"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	"k8s.io/client-go/util/retry"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	daosv1alpha1 "github.com/gluesys/daos-operator/api/v1alpha1"
	"github.com/gluesys/daos-operator/internal/discovery"
	"github.com/gluesys/daos-operator/internal/dmg"
	"github.com/gluesys/daos-operator/internal/render"
)

// DaosSystemReconciler reconciles a DaosSystem object.
//
// Phase 2 step 1 (#7): select nodes, read per-node facts from Node annotations,
// refuse nodes that share a physical NVMe (dual-port chassis), pick the
// management-service replicas, and render one daos_server.yml ConfigMap per
// node plus the agent and control configs. Host preparation (#8) writes the
// facts, server workloads (#9) run one pinned StatefulSet per rendered node,
// and the format approval gate (#10) builds on what is left in status.
//
// Rules carried from the ADRs: status mirrors what we observe, it is never a
// second source of truth; nothing here can destroy data.
type DaosSystemReconciler struct {
	client.Client
	// APIReader reads the DaosSystem uncached at the start of a reconcile (see Reconcile).
	// nil falls back to the cached Client (tests).
	APIReader client.Reader
	Scheme    *runtime.Scheme
	// Dmg runs the admin tool as Jobs (#10). nil disables the format/membership step.
	Dmg dmg.Runner
	// Recorder emits Events for format decisions; nil is allowed.
	Recorder record.EventRecorder
	// DisableProbeHold runs a dmg query on every reconcile (tests only).
	DisableProbeHold bool
}

const (
	defaultControlPort = int32(10001)
	requeueSlow        = 30 * time.Second
	keyServerYML       = "daos_server.yml"
)

// controlPortOf is the control-plane port every component must agree on.
// hugepagesOf is spec.nrHugepages with the documented default.
func hugepagesOf(sys *daosv1alpha1.DaosSystem) int32 {
	if sys.Spec.NrHugepages == nil {
		return 8192
	}
	return *sys.Spec.NrHugepages
}

// helpersOf is engine.helpers with the documented default.
func helpersOf(e daosv1alpha1.EngineSpec) int32 {
	if e.Helpers == nil {
		return 2
	}
	return *e.Helpers
}

func controlPortOf(sys *daosv1alpha1.DaosSystem) int32 {
	if sys.Spec.ControlPort > 0 {
		return sys.Spec.ControlPort
	}
	return defaultControlPort
}

// withCredentials appends spec.client.clientUserMap to a rendered agent config.
// Every agent reads this one file (CSI node plugin sidecar, client agent
// DaemonSet, Job and gateway sidecars), so the map applies to all of them.
func withCredentials(sys *daosv1alpha1.DaosSystem, agent string) (string, error) {
	m := make(map[string]render.MappedUser, len(sys.Spec.Client.ClientUserMap))
	for k, u := range sys.Spec.Client.ClientUserMap {
		m[k] = render.MappedUser{User: u.User, Group: u.Group, Groups: u.Groups}
	}
	cred, err := render.AgentCredentials(m)
	if err != nil {
		return "", fmt.Errorf("spec.client.clientUserMap: %w", err)
	}
	return agent + cred, nil
}

// clientIfaces is what the agent may hand a client as its fabric interface.
// Unset means the interfaces the engines use: on a Kubernetes node the agent's
// own scan also finds the CNI interfaces, and a client given one of those
// cannot reach an engine.
func clientIfaces(sys *daosv1alpha1.DaosSystem) []string {
	if l := sys.Spec.Client.IncludeFabricIfaces; l != nil {
		return *l
	}
	var out []string
	seen := map[string]bool{}
	for _, e := range sys.Spec.Engines {
		if e.FabricIface != "" && !seen[e.FabricIface] {
			seen[e.FabricIface] = true
			out = append(out, e.FabricIface)
		}
	}
	return out
}

// +kubebuilder:rbac:groups=daos.gluesys.com,resources=daossystems,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=daos.gluesys.com,resources=daossystems/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=daos.gluesys.com,resources=daossystems/finalizers,verbs=update
// +kubebuilder:rbac:groups="",resources=nodes,verbs=get;list;watch
// +kubebuilder:rbac:groups="",resources=namespaces,verbs=get;list;watch;create
// +kubebuilder:rbac:groups="",resources=configmaps,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups="",resources=events,verbs=create;patch

// Reconcile renders the per-node configuration for a DaosSystem.
func (r *DaosSystemReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	log := logf.FromContext(ctx)
	sys := &daosv1alpha1.DaosSystem{}
	// The status is rebuilt from this copy and replaces the stored one at the end, so it must
	// not be older than what the previous reconcile wrote. The informer cache can be: on the CI
	// cluster lastRankOp moved back from a finished reintegrate to the earlier clear-exclude and
	// a finished exclude stayed "is running" (2026-10-03). Read it from the API server.
	var reader client.Reader = r.Client
	if r.APIReader != nil {
		reader = r.APIReader
	}
	if err := reader.Get(ctx, req.NamespacedName, sys); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if !sys.DeletionTimestamp.IsZero() {
		return ctrl.Result{}, nil // owned ConfigMaps are garbage-collected
	}
	ns := sys.Spec.Namespace
	if ns == "" {
		ns = "daos-system"
	}

	// 1. select nodes. An external system runs no servers here: the only nodes it needs
	// are the ones its Jobs run on.
	selector := sys.Spec.NodeSelector
	if external(sys) {
		selector = jobNodeSelector(sys)
	}
	nodes := &corev1.NodeList{}
	if err := r.List(ctx, nodes, client.MatchingLabels(selector)); err != nil {
		return ctrl.Result{}, err
	}
	sort.Slice(nodes.Items, func(i, j int) bool { return nodes.Items[i].Name < nodes.Items[j].Name })
	msWant := int(sys.Spec.MsReplicas)
	if msWant == 0 || external(sys) {
		msWant = 1 // an external system keeps its management service elsewhere
	}
	// carry what dmg told us last time; the format step (#10) overwrites it when it learns more
	status := daosv1alpha1.DaosSystemStatus{Conditions: sys.Status.Conditions,
		Formatted: sys.Status.Formatted, PendingFormat: sys.Status.PendingFormat, FormatTime: sys.Status.FormatTime,
		LastQueryTime: sys.Status.LastQueryTime, Ranks: sys.Status.Ranks, RanksJoined: sys.Status.RanksJoined,
		RanksTotal: sys.Status.RanksTotal, ObservedVersion: sys.Status.ObservedVersion, Upgrade: sys.Status.Upgrade,
		Certificates: sys.Status.Certificates, LastRankOp: sys.Status.LastRankOp, LastFormat: sys.Status.LastFormat}
	for _, n := range nodes.Items {
		status.SelectedNodes = append(status.SelectedNodes, n.Name)
	}
	// host preparation runs on whatever matches the selector, so facts arrive even
	// before there are enough nodes for the management service
	if len(nodes.Items) > 0 {
		if err := r.ensureNamespace(ctx, ns); err != nil {
			return ctrl.Result{}, err
		}
		// host preparation belongs to nodes we run engines on; an external system
		// prepares its own hosts
		if !external(sys) {
			if err := r.ensureHostPrep(ctx, sys, ns); err != nil {
				return ctrl.Result{}, err
			}
		}
	}
	if len(nodes.Items) < msWant {
		setCond(&status, daosv1alpha1.ConditionNodesSelected, metav1.ConditionFalse, "InsufficientNodes",
			fmt.Sprintf("%d node(s) match nodeSelector %v, need at least %s", len(nodes.Items), selector, nodesNeeded(sys, msWant)))
		setCond(&status, daosv1alpha1.ConditionConfigRendered, metav1.ConditionFalse, "Waiting", "no configuration rendered")
		setCond(&status, daosv1alpha1.ConditionReady, metav1.ConditionFalse, "NotReady", "waiting for nodes")
		return r.updateStatus(ctx, sys, status, requeueSlow)
	}
	setCond(&status, daosv1alpha1.ConditionNodesSelected, metav1.ConditionTrue, "Selected", fmt.Sprintf("%d node(s)", len(nodes.Items)))

	if external(sys) {
		return r.reconcileExternal(ctx, sys, ns, status)
	}
	if len(sys.Spec.Engines) == 0 {
		setCond(&status, daosv1alpha1.ConditionConfigRendered, metav1.ConditionFalse, "NoEngines",
			"spec.engines is empty: define at least one engine, or set spec.externalMsReplicas to consume a DAOS system run elsewhere")
		setCond(&status, daosv1alpha1.ConditionReady, metav1.ConditionFalse, "NotReady", "no engines defined")
		return r.updateStatus(ctx, sys, status, requeueSlow)
	}

	// 2. facts and drive-conflict check
	facts := make([]discovery.NodeFacts, 0, len(nodes.Items))
	for i := range nodes.Items {
		facts = append(facts, discovery.FromNode(&nodes.Items[i]))
	}
	conflicts := discovery.DriveConflicts(facts)
	conflicted := map[string]string{}
	if len(conflicts) > 0 {
		var msgs []string
		for dsn, ns := range conflicts {
			msgs = append(msgs, fmt.Sprintf("DSN %s on %s", dsn, strings.Join(ns, "+")))
			for _, n := range ns {
				conflicted[n] = dsn
			}
		}
		sort.Strings(msgs)
		setCond(&status, daosv1alpha1.ConditionDriveConflict, metav1.ConditionTrue, "SharedPhysicalDrive",
			"nodes expose the same NVMe (dual-port chassis); they are excluded until fixed: "+strings.Join(msgs, "; "))
	} else {
		setCond(&status, daosv1alpha1.ConditionDriveConflict, metav1.ConditionFalse, "None", "no shared drives detected")
	}

	// 3. management-service replicas: the ones already recorded keep the role,
	// then the first healthy nodes by name fill the rest. Picking purely by name
	// would hand the role to a node added later that happens to sort earlier --
	// it would find itself in its own mgmt_svc_replicas and bootstrap a second
	// system instead of joining, and the running ranks would be pointed at an
	// MS that holds none of their data.
	var msAddrs []string
	addrOf := map[string]string{}
	for _, f := range facts {
		if _, bad := conflicted[f.Name]; bad {
			continue
		}
		addrOf[f.Name] = f.ControlAddr
	}
	taken := map[string]bool{}
	for _, n := range sys.Status.MsReplicaNodes {
		if a, ok := addrOf[n]; ok && !taken[n] && len(msAddrs) < msWant {
			status.MsReplicaNodes = append(status.MsReplicaNodes, n)
			msAddrs = append(msAddrs, a)
			taken[n] = true
		}
	}
	for _, f := range facts {
		if taken[f.Name] || len(msAddrs) >= msWant {
			continue
		}
		if a, ok := addrOf[f.Name]; ok {
			status.MsReplicaNodes = append(status.MsReplicaNodes, f.Name)
			msAddrs = append(msAddrs, a)
			taken[f.Name] = true
		}
	}
	if len(msAddrs) < msWant {
		setCond(&status, daosv1alpha1.ConditionConfigRendered, metav1.ConditionFalse, "InsufficientHealthyNodes",
			fmt.Sprintf("only %d conflict-free node(s) for msReplicas=%d", len(msAddrs), msWant))
		setCond(&status, daosv1alpha1.ConditionReady, metav1.ConditionFalse, "NotReady", "waiting for conflict-free nodes")
		return r.updateStatus(ctx, sys, status, requeueSlow)
	}

	// 4. namespace
	if err := r.ensureNamespace(ctx, ns); err != nil {
		return ctrl.Result{}, err
	}

	// 4b. transport certificates (#16): generated once when allowInsecure=false
	certsSecret, err := r.ensureCerts(ctx, sys, ns, &status)
	if err != nil {
		return ctrl.Result{}, err
	}

	// 5. per-node server config
	rendered, allReady := 0, true
	var hostlist, serversNotReady []string
	for _, f := range facts {
		ncs := daosv1alpha1.NodeConfigStatus{Node: f.Name, ControlAddr: f.ControlAddr}
		if !serverEnabled(sys) {
			// disabling servers must remove the workload even when the node's facts are
			// gone (hostprep rewrote them) or it is excluded below
			if err := r.ensureServer(ctx, sys, ns, f.Name, "", nil, ""); err != nil {
				return ctrl.Result{}, err
			}
		}
		if dsn, bad := conflicted[f.Name]; bad {
			ncs.Message = "excluded: shares physical drive " + dsn + " with another node"
			allReady = false
			status.NodeConfigs = append(status.NodeConfigs, ncs)
			continue
		}
		cfg := render.ServerConfig{Label: sys.Name, SystemName: systemName(sys), MsReplicas: msAddrs, Port: controlPortOf(sys),
			Provider: sys.Spec.Provider, NrHugepages: hugepagesOf(sys), AllowInsecure: sys.Spec.AllowInsecure,
			TelemetryPort: telemetryPort(sys), SystemRamReservedGiB: sys.Spec.SystemRamReservedGiB, DisableVFIO: sys.Spec.DisableVFIO}
		var missing, fileHints []string
		for i, e := range sys.Spec.Engines {
			fabric, bdevs, numa, miss := discovery.Resolve(e, f)
			// hostprep discovers NVMe and block devices, never files: a file-class
			// engine waiting for node facts would wait forever (#16)
			if e.BdevClass == "file" && len(e.BdevTiers) == 0 && len(bdevs) == 0 {
				miss = withoutBdevList(miss)
				fileHints = append(fileHints, fmt.Sprintf("spec.engines[%d].bdevList", i))
			}
			port := e.FabricPort
			if port == 0 {
				port = 31316
			}
			eng := render.Engine{Index: i, Targets: e.Targets, Helpers: helpersOf(e),
				FabricIface: fabric, FabricPort: port + int32(i)*100, PinnedNuma: numa, ScmSizeGiB: e.ScmSizeGiB, Bdevs: bdevs,
				BdevClass: e.BdevClass, BdevSizeGiB: e.BdevSizeGiB}
			count := len(bdevs)
			if len(e.BdevTiers) > 0 {
				// the tiers carry the devices now: the single-tier annotation is
				// not what this engine is missing
				miss = withoutBdevList(miss)
				count = 0
				for ti, t := range e.BdevTiers {
					devs := discovery.ResolveTier(t, ti, f.Ann)
					if len(devs) == 0 && t.Class == "file" {
						fileHints = append(fileHints, fmt.Sprintf("spec.engines[%d].bdevTiers[%d].bdevList", i, ti))
					} else if len(devs) == 0 {
						miss = append(miss, fmt.Sprintf("%s%d", daosv1alpha1.AnnotationBdevListTierPrefix, ti))
					}
					eng.Tiers = append(eng.Tiers, render.Tier{Class: t.Class, Roles: t.Roles, Bdevs: devs, SizeGiB: t.BdevSizeGiB})
					count += len(devs)
				}
			}
			missing = append(missing, miss...)
			cfg.Engines = append(cfg.Engines, eng)
			ncs.FabricIface, ncs.BdevCount = fabric, int32(count)
		}
		if len(missing) > 0 || len(fileHints) > 0 {
			var why []string
			if len(fileHints) > 0 {
				why = append(why, "bdevClass file needs file paths, which no node fact provides: set "+strings.Join(fileHints, ", ")+
					" (e.g. [/var/daos/bdev0]) or annotate the node with "+daosv1alpha1.AnnotationBdevList)
			}
			if len(missing) > 0 {
				why = append(why, "waiting for node facts: "+strings.Join(uniq(missing), ", "))
			}
			ncs.Message = strings.Join(why, "; ")
			allReady = false
			status.NodeConfigs = append(status.NodeConfigs, ncs)
			continue
		}
		yml, err := render.Server(cfg)
		if err != nil {
			ncs.Message = err.Error()
			allReady = false
			status.NodeConfigs = append(status.NodeConfigs, ncs)
			continue
		}
		cmName := fmt.Sprintf("%s-server-%s", sys.Name, f.Name)
		if err := r.upsertConfigMap(ctx, sys, ns, cmName, f.Name, map[string]string{keyServerYML: yml}); err != nil {
			return ctrl.Result{}, err
		}
		ncs.ConfigMap, ncs.Ready = cmName, true
		rendered++
		hostlist = append(hostlist, f.ControlAddr)
		// 5b. pinned server workload for this node (#9)
		if err := r.ensureServer(ctx, sys, ns, f.Name, cmName, cfg.Engines, certsSecret); err != nil {
			return ctrl.Result{}, fmt.Errorf("server workload for %s: %w", f.Name, err)
		}
		if serverEnabled(sys) {
			ncs.Workload = serverWorkloadName(sys, f.Name)
			ready, why := r.serverReady(ctx, sys, ns, f.Name)
			ncs.ServerReady = ready
			if !ready {
				serversNotReady = append(serversNotReady, f.Name+": "+why)
			}
		}
		status.NodeConfigs = append(status.NodeConfigs, ncs)
	}

	// 6. agent + control configs
	agentYML, err := withCredentials(sys, render.Agent(systemName(sys), msAddrs, controlPortOf(sys), sys.Spec.AllowInsecure, clientIfaces(sys)))
	if err != nil {
		return ctrl.Result{}, err
	}
	if err := r.upsertConfigMap(ctx, sys, ns, sys.Name+"-agent", "", map[string]string{
		"daos_agent.yml": agentYML}); err != nil {
		return ctrl.Result{}, err
	}
	if err := r.upsertConfigMap(ctx, sys, ns, sys.Name+"-control", "", map[string]string{
		"daos_control.yml": render.Control(systemName(sys), hostlist, controlPortOf(sys), sys.Spec.AllowInsecure)}); err != nil {
		return ctrl.Result{}, err
	}
	// per-node client agents for pods that bring no sidecar of their own
	if err := r.setClientAgentCondition(ctx, sys, ns, &status); err != nil {
		return ctrl.Result{}, err
	}

	if allReady {
		setCond(&status, daosv1alpha1.ConditionConfigRendered, metav1.ConditionTrue, "Rendered", fmt.Sprintf("%d server config(s) + agent + control", rendered))
	} else {
		setCond(&status, daosv1alpha1.ConditionConfigRendered, metav1.ConditionFalse, "Partial",
			fmt.Sprintf("%d of %d node(s) rendered; see nodeConfigs", rendered, len(facts)))
	}
	// 7. server workloads
	requeue := time.Duration(0)
	switch {
	case !serverEnabled(sys):
		setCond(&status, daosv1alpha1.ConditionServersReady, metav1.ConditionFalse, "Disabled", "spec.server.enabled=false: configuration only, no server pods")
	case rendered == 0:
		setCond(&status, daosv1alpha1.ConditionServersReady, metav1.ConditionFalse, "NoWorkloads", "no node rendered yet")
	case len(serversNotReady) > 0:
		sort.Strings(serversNotReady)
		setCond(&status, daosv1alpha1.ConditionServersReady, metav1.ConditionFalse, "PodsNotReady", strings.Join(serversNotReady, "; "))
		requeue = requeueSlow // pod status changes are not watched; poll
	default:
		setCond(&status, daosv1alpha1.ConditionServersReady, metav1.ConditionTrue, "AllReady", fmt.Sprintf("%d server pod(s) ready", rendered))
	}
	// 7b. telemetry (#12): metrics Service (+ ServiceMonitor when the CRD exists)
	if err := r.ensureTelemetry(ctx, sys, ns, &status); err != nil {
		return ctrl.Result{}, err
	}

	// 7c. full-stop upgrade (#13): while it runs, membership is expected to be down
	upgrading, upRequeue, err := r.reconcileUpgrade(ctx, sys, ns, rendered, &status)
	if err != nil {
		return ctrl.Result{}, err
	}
	if upgrading {
		setCond(&status, daosv1alpha1.ConditionReady, metav1.ConditionFalse, "Upgrading", status.Upgrade.Phase+": "+status.Upgrade.Message)
		setCond(&status, daosv1alpha1.ConditionEnginesReady, metav1.ConditionUnknown, "Upgrading", "engines are stopped and restarted by the upgrade")
		log.Info("upgrading", "system", sys.Name, "phase", status.Upgrade.Phase)
		return r.updateStatus(ctx, sys, status, minRequeue(requeue, upRequeue))
	}
	requeue = minRequeue(requeue, upRequeue)

	// 8. format gate and membership (#10)
	nodeByAddr := map[string]string{}
	for _, f := range facts {
		nodeByAddr[f.ControlAddr] = f.Name
	}
	serversAllReady := serverEnabled(sys) && rendered > 0 && len(serversNotReady) == 0
	fmtRequeue, err := r.reconcileFormat(ctx, sys, formatInput{ns: ns, nodeByAddr: nodeByAddr, rendered: rendered, serversAllReady: serversAllReady}, &status)
	if err != nil {
		return ctrl.Result{}, err
	}
	requeue = minRequeue(requeue, fmtRequeue)

	// 8b. rank membership operations requested by a human (#20)
	rankRequeue, err := r.reconcileRankOp(ctx, sys, ns, &status)
	if err != nil {
		return ctrl.Result{}, err
	}
	requeue = minRequeue(requeue, rankRequeue)

	// 8c. engines (#37): a Ready server pod only means the control plane listens
	leftover, err := r.leftoverServers(ctx, sys, ns, &status)
	if err != nil {
		return ctrl.Result{}, err
	}
	setEnginesCondition(sys, &status, serversAllReady, leftover)

	// 8d. start engines that died under a Ready server pod (§13 #24)
	restartRequeue, err := r.reconcileEngineRestart(ctx, sys, ns, &status)
	if err != nil {
		return ctrl.Result{}, err
	}
	requeue = minRequeue(requeue, restartRequeue)

	// 9. Ready = every rendered server up, formatted, all ranks joined. Ranks retired by an
	// administrator (see setEnginesCondition) stay in the member list and are not waited for.
	ranksWanted := status.RanksTotal - retiredRanks(&status, leftover)
	switch {
	case !serverEnabled(sys):
		setCond(&status, daosv1alpha1.ConditionReady, metav1.ConditionFalse, "ServersDisabled", "spec.server.enabled=false")
	case !serversAllReady:
		setCond(&status, daosv1alpha1.ConditionReady, metav1.ConditionFalse, "ServersNotReady", "not every server pod is ready")
	case status.PendingFormat && !status.Formatted:
		setCond(&status, daosv1alpha1.ConditionReady, metav1.ConditionFalse, "AwaitingFormat", "storage is not formatted; see condition Formatted")
	case !status.Formatted:
		setCond(&status, daosv1alpha1.ConditionReady, metav1.ConditionFalse, "FormatUnknown", "management service state unknown; see condition Formatted")
	case enginesReason(&status) == "StaleMembers":
		setCond(&status, daosv1alpha1.ConditionReady, metav1.ConditionFalse, "StaleMembers",
			fmt.Sprintf("%d ranks joined, but some are left from an earlier install on nodes without a server pod; see condition EnginesReady", status.RanksJoined))
	case ranksWanted > 0 && status.RanksJoined == ranksWanted && enginesDown(&status):
		// every rank DAOS knows joined, but an engine never registered: counting ranks alone
		// read this as Ready with half the engines gone (mixed-2engine, 2026-10-05)
		setCond(&status, daosv1alpha1.ConditionReady, metav1.ConditionFalse, "EnginesDown",
			fmt.Sprintf("%d ranks joined, but not every engine registered; see condition EnginesReady", status.RanksJoined))
	case ranksWanted <= 0 || status.RanksJoined < ranksWanted:
		msg := fmt.Sprintf("%d/%d ranks joined", status.RanksJoined, ranksWanted)
		if c := findCond(&status, daosv1alpha1.ConditionEnginesReady); c != nil && c.Status == metav1.ConditionFalse {
			msg += "; see condition EnginesReady: server pods are up but engines are not"
		}
		setCond(&status, daosv1alpha1.ConditionReady, metav1.ConditionFalse, "RanksNotJoined", msg)
	default:
		setCond(&status, daosv1alpha1.ConditionReady, metav1.ConditionTrue, "Ready", fmt.Sprintf("%d ranks joined", status.RanksJoined))
	}
	log.Info("rendered", "system", sys.Name, "nodes", len(facts), "configmaps", rendered, "conflicts", len(conflicts),
		"serversNotReady", len(serversNotReady), "formatted", status.Formatted, "pendingFormat", status.PendingFormat, "ranks", status.RanksJoined)
	return r.updateStatus(ctx, sys, status, requeue)
}

// noteRanksDown exports the ranks not joined and since when, and warns about it past
// outageWarnAfter, again every outageWarnEvery (outage.go).
func (r *DaosSystemReconciler) noteRanksDown(sys *daosv1alpha1.DaosSystem, st *daosv1alpha1.DaosSystemStatus) {
	if !sys.DeletionTimestamp.IsZero() {
		systemRanksDown.DeleteLabelValues(sys.Name)
		systemRanksDownSeconds.DeleteLabelValues(sys.Name)
		outageWarnDue("system/"+sys.Name, time.Time{}, time.Time{}, false)
		return
	}
	// ranks down: not joined, and not taken out on purpose (dmg system stop, admin exclude)
	n := int32(0)
	for _, rk := range st.Ranks {
		if rk.State != memberJoined && rk.State != "adminexcluded" && rk.State != "stopped" {
			n++
		}
	}
	since, msg, down := systemNotReadySince(st)
	down = down && n > 0
	now := time.Now()
	systemRanksDown.WithLabelValues(sys.Name).Set(float64(n))
	if !down {
		systemRanksDownSeconds.WithLabelValues(sys.Name).Set(0)
	} else {
		systemRanksDownSeconds.WithLabelValues(sys.Name).Set(now.Sub(since).Seconds())
	}
	if outageWarnDue("system/"+sys.Name, since, now, down) {
		var ranks []string
		for _, rk := range st.Ranks {
			if rk.State != memberJoined && rk.State != "adminexcluded" && rk.State != "stopped" {
				ranks = append(ranks, fmt.Sprintf("%d %s on %s", rk.Rank, rk.State, rk.Node))
			}
		}
		r.event(sys, corev1.EventTypeWarning, "RanksDown", fmt.Sprintf("ranks not joined for %s (%s): %s. "+
			"Pools with a pool-service replica on them may have lost their quorum and stopped answering",
			now.Sub(since).Round(time.Minute), msg, strings.Join(ranks, ", ")))
	}
}

// external reports whether this DaosSystem only consumes an existing DAOS
// system (spec.externalMsReplicas). The operator then runs no servers, no host
// preparation and no upgrades; it renders client configuration and drives the
// admin commands from the nodes that match the selector.
func external(sys *daosv1alpha1.DaosSystem) bool {
	return len(sys.Spec.ExternalMsReplicas) > 0
}

// nodesNeeded words what the node selection is short of.
func nodesNeeded(sys *daosv1alpha1.DaosSystem, msWant int) string {
	if external(sys) {
		return "one for the dmg Jobs of this external system (spec.jobNodeSelector, else spec.nodeSelector)"
	}
	return fmt.Sprintf("msReplicas=%d", msWant)
}

// jobNodeSelector is where the dmg and daos Jobs of a system run: spec.jobNodeSelector
// when set, else the storage nodes.
func jobNodeSelector(sys *daosv1alpha1.DaosSystem) map[string]string {
	if len(sys.Spec.JobNodeSelector) > 0 {
		return sys.Spec.JobNodeSelector
	}
	return sys.Spec.NodeSelector
}

func systemName(sys *daosv1alpha1.DaosSystem) string {
	// spec.systemName; default daos_server. The packaged daos_server.yml says the
	// name "must not be changed from the default", but 2.8 systems with other
	// names exist (the FlexA test bed runs as daos_flexa), so it is configurable.
	if sys.Spec.SystemName != "" {
		return sys.Spec.SystemName
	}
	return "daos_server"
}

func minRequeue(a, b time.Duration) time.Duration {
	switch {
	case a == 0:
		return b
	case b == 0:
		return a
	case a < b:
		return a
	}
	return b
}

// withoutBdevList drops the single-tier bdev-list entry: an engine that
// declares tiers is not waiting for that annotation.
func withoutBdevList(miss []string) []string {
	out := miss[:0]
	for _, m := range miss {
		if m != daosv1alpha1.AnnotationBdevList {
			out = append(out, m)
		}
	}
	return out
}

func uniq(in []string) []string {
	seen := map[string]bool{}
	var out []string
	for _, s := range in {
		if !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	sort.Strings(out)
	return out
}

func setCond(st *daosv1alpha1.DaosSystemStatus, t string, v metav1.ConditionStatus, reason, msg string) {
	meta.SetStatusCondition(&st.Conditions, metav1.Condition{Type: t, Status: v, Reason: reason, Message: msg})
}

func (r *DaosSystemReconciler) updateStatus(ctx context.Context, sys *daosv1alpha1.DaosSystem, st daosv1alpha1.DaosSystemStatus, requeue time.Duration) (ctrl.Result, error) {
	r.noteRanksDown(sys, &st)
	err := retry.RetryOnConflict(retry.DefaultBackoff, func() error {
		latest := &daosv1alpha1.DaosSystem{}
		if err := r.Get(ctx, types.NamespacedName{Name: sys.Name}, latest); err != nil {
			return err
		}
		latest.Status = st
		return r.Status().Update(ctx, latest)
	})
	if err != nil {
		return ctrl.Result{}, err
	}
	if requeue > 0 {
		return ctrl.Result{RequeueAfter: requeue}, nil
	}
	return ctrl.Result{}, nil
}

func (r *DaosSystemReconciler) ensureNamespace(ctx context.Context, name string) error {
	ns := &corev1.Namespace{}
	err := r.Get(ctx, types.NamespacedName{Name: name}, ns)
	if apierrors.IsNotFound(err) {
		ns = &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: name, Labels: map[string]string{"app.kubernetes.io/managed-by": "daos-operator"}}}
		if err := r.Create(ctx, ns); err != nil && !apierrors.IsAlreadyExists(err) {
			return err
		}
		return nil
	}
	return err
}

func (r *DaosSystemReconciler) upsertConfigMap(ctx context.Context, sys *daosv1alpha1.DaosSystem, ns, name, node string, data map[string]string) error {
	cm := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns}}
	_, err := controllerutil.CreateOrUpdate(ctx, r.Client, cm, func() error {
		if cm.Labels == nil {
			cm.Labels = map[string]string{}
		}
		cm.Labels["app.kubernetes.io/name"] = "daos"
		cm.Labels["app.kubernetes.io/managed-by"] = "daos-operator"
		cm.Labels[daosv1alpha1.LabelSystem] = sys.Name
		if node != "" {
			cm.Labels[daosv1alpha1.LabelNode] = node
		}
		cm.Data = data
		// A namespaced object may be owned by a cluster-scoped owner.
		return controllerutil.SetControllerReference(sys, cm, r.Scheme)
	})
	return err
}

// SetupWithManager sets up the controller with the Manager.
func (r *DaosSystemReconciler) SetupWithManager(mgr ctrl.Manager) error {
	nodeToSystems := handler.EnqueueRequestsFromMapFunc(func(ctx context.Context, _ client.Object) []reconcile.Request {
		list := &daosv1alpha1.DaosSystemList{}
		if err := mgr.GetClient().List(ctx, list); err != nil {
			return nil
		}
		reqs := make([]reconcile.Request, 0, len(list.Items))
		for _, s := range list.Items {
			reqs = append(reqs, reconcile.Request{NamespacedName: types.NamespacedName{Name: s.Name}})
		}
		return reqs
	})
	return ctrl.NewControllerManagedBy(mgr).
		For(&daosv1alpha1.DaosSystem{}).
		Owns(&corev1.ConfigMap{}).
		Owns(&appsv1.DaemonSet{}).
		Owns(&appsv1.StatefulSet{}).
		Owns(&batchv1.Job{}).
		Owns(&corev1.Service{}).
		Owns(&corev1.Secret{}).
		Watches(&corev1.Node{}, nodeToSystems,
			// only label/annotation changes matter here; heartbeat status updates must not fan out
			// to every DaosSystem
			// nolint:staticcheck
			builderWithPredicates(predicate.Or(predicate.LabelChangedPredicate{}, predicate.AnnotationChangedPredicate{}))).
		Named("daossystem").
		Complete(r)
}

func builderWithPredicates(p predicate.Predicate) builder.WatchesOption {
	return builder.WithPredicates(p)
}

// enginesDown reports EnginesReady=False (an engine that should run on a Ready server pod does not).
func enginesReason(st *daosv1alpha1.DaosSystemStatus) string {
	if c := findCond(st, daosv1alpha1.ConditionEnginesReady); c != nil {
		return c.Reason
	}
	return ""
}

func enginesDown(st *daosv1alpha1.DaosSystemStatus) bool {
	c := findCond(st, daosv1alpha1.ConditionEnginesReady)
	return c != nil && c.Status == metav1.ConditionFalse
}
