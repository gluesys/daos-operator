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

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	daosv1alpha1 "github.com/gluesys/daos-operator/api/v1alpha1"
	"github.com/gluesys/daos-operator/internal/discovery"
)

// engineDownHint is where the cause of a dead engine is: daos_server keeps running and the
// pod stays Ready, so neither pod status nor the server's exit message carries it (#37).
const engineDownHint = "the server pod is up but its engine is not: read /var/log/daos/daos_engine.*.log " +
	"in that pod (kubectl exec). A common cause is hugepages exhausted on the node (DER_NOMEM)"

// staleMembersHint is what to do about ranks the management service remembers on nodes
// without a server pod of this system.
const staleMembersHint = "the server nodes keep /var/daos/<system>/control_metadata across helm uninstall, and a " +
	"reinstall with another layout reuses it. Pool operations that span these ranks hang. Either put the " +
	"servers back on those nodes, or remove the system and clear /var/daos/<system> on every server node " +
	"before installing again (that erases its pools)"

// membershipKnown reports whether status.ranks is an answer from the management service and
// not the placeholder left right after a format.
func membershipKnown(status *daosv1alpha1.DaosSystemStatus) bool {
	c := findCond(status, daosv1alpha1.ConditionFormatted)
	return c != nil && c.Status == metav1.ConditionTrue && !strings.HasSuffix(c.Message, "querying membership")
}

// setEnginesCondition compares, per node with a Ready server pod, the engines the spec runs
// there with the ranks that joined from that node.
//
// leftover names, by node name and control address, the server workloads this DaosSystem
// still has on nodes that left the nodeSelector (leftoverServers).
func setEnginesCondition(sys *daosv1alpha1.DaosSystem, status *daosv1alpha1.DaosSystemStatus, serversAllReady bool, leftover map[string]string) {
	switch {
	case !serverEnabled(sys):
		setCond(status, daosv1alpha1.ConditionEnginesReady, metav1.ConditionFalse, "ServersDisabled", "spec.server.enabled=false")
		return
	case !serversAllReady:
		setCond(status, daosv1alpha1.ConditionEnginesReady, metav1.ConditionUnknown, "ServersNotReady", "not every server pod is ready; see condition ServersReady")
		return
	case !membershipKnown(status):
		setCond(status, daosv1alpha1.ConditionEnginesReady, metav1.ConditionUnknown, "MembershipUnknown", "the management service has not reported the ranks; see condition Formatted")
		return
	}
	// A rank on a node where this DaosSystem runs no server is one the management service
	// remembers from an earlier install: /var/daos/<name> outlives helm uninstall, and a
	// reinstall with another layout (fewer nodes, other fabric) reuses its control_raft.
	// The rank still reads Joined, so counting ranks says Ready while pool operations
	// that need it hang (#38, lane A kdev-3rank -> kdev-1rank, 2026-10-20).
	served := map[string]bool{}
	for _, nc := range status.NodeConfigs {
		if nc.Workload != "" {
			served[nc.Node] = true
		}
	}
	// A rank a human excluded (dmg system exclude) on a node that has no server any more
	// is a retired one: DAOS 2.8 has no command that removes a member, so it stays in the
	// list for good. It cannot be the trap above (an AdminExcluded rank is refused when it
	// tries to join and is left out of pool operations), so it is named, not counted.
	// While that node still carries a server workload of this system the removal is not
	// finished (the operator never deletes a workload on its own): say so instead.
	var stale, retired, unfinished []string
	for _, r := range status.Ranks {
		switch {
		case served[r.Node]:
		case r.State == memberAdminExcluded && leftover[r.Node] != "":
			unfinished = append(unfinished, fmt.Sprintf("rank %d at %s (StatefulSet %s)", r.Rank, r.Node, leftover[r.Node]))
		case r.State == memberAdminExcluded && leftover[leftoverUnresolved] != "":
			unfinished = append(unfinished, fmt.Sprintf("rank %d at %s (perhaps StatefulSet %s, whose Node is deleted and which records no address)",
				r.Rank, r.Node, leftover[leftoverUnresolved]))
		case r.State == memberAdminExcluded:
			retired = append(retired, fmt.Sprintf("rank %d at %s", r.Rank, r.Node))
		default:
			stale = append(stale, fmt.Sprintf("rank %d at %s (%s)", r.Rank, r.Node, r.State))
		}
	}
	if len(stale) > 0 {
		setCond(status, daosv1alpha1.ConditionEnginesReady, metav1.ConditionFalse, "StaleMembers",
			strings.Join(stale, ", ")+": the management service lists these ranks but no server pod of this system runs there; "+staleMembersHint)
		return
	}
	if len(unfinished) > 0 {
		setCond(status, daosv1alpha1.ConditionEnginesReady, metav1.ConditionFalse, "ExcludedServerRemains",
			strings.Join(unfinished, ", ")+": excluded by an administrator on a node that left spec.nodeSelector, but the server "+
				"workload of this system is still there. Delete that StatefulSet to finish removing the node, or label the node again")
		return
	}
	want := len(sys.Spec.Engines)
	joined, others := map[string]int{}, map[string][]string{}
	for _, r := range status.Ranks {
		if r.State == memberJoined {
			joined[r.Node]++
		} else {
			others[r.Node] = append(others[r.Node], fmt.Sprintf("rank %d %s", r.Rank, r.State))
		}
	}
	var down []string
	nodes, total := 0, 0
	for _, nc := range status.NodeConfigs {
		if nc.Workload == "" || !nc.ServerReady {
			continue
		}
		nodes++
		total += joined[nc.Node]
		if joined[nc.Node] >= want {
			continue
		}
		why := "no rank registered: not formatted yet, or the engine died before joining"
		if o := others[nc.Node]; len(o) > 0 {
			why = strings.Join(o, ", ")
		}
		down = append(down, fmt.Sprintf("%s: %d/%d engine(s) joined (%s)", nc.Node, joined[nc.Node], want, why))
	}
	if len(down) > 0 {
		sort.Strings(down)
		setCond(status, daosv1alpha1.ConditionEnginesReady, metav1.ConditionFalse, "EnginesDown", strings.Join(down, "; ")+"; "+engineDownHint)
		return
	}
	msg := fmt.Sprintf("%d/%d engine(s) joined on %d node(s)", total, want*nodes, nodes)
	if len(retired) > 0 {
		msg += "; not counted, excluded by an administrator on a node without a server pod: " + strings.Join(retired, ", ")
	}
	setCond(status, daosv1alpha1.ConditionEnginesReady, metav1.ConditionTrue, "AllJoined", msg)
}

// retiredRanks counts the ranks setEnginesCondition leaves out: excluded by an
// administrator, on a node where this DaosSystem has no server workload.
func retiredRanks(status *daosv1alpha1.DaosSystemStatus, leftover map[string]string) int32 {
	served := servedNodes(status)
	var n int32
	for _, r := range status.Ranks {
		if rankRetired(served, leftover, r.Node, r.State) {
			n++
		}
	}
	return n
}

// servedNodes are the nodes where this DaosSystem renders a server workload.
func servedNodes(status *daosv1alpha1.DaosSystemStatus) map[string]bool {
	served := map[string]bool{}
	for _, nc := range status.NodeConfigs {
		if nc.Workload != "" {
			served[nc.Node] = true
		}
	}
	return served
}

// rankRetired is the rule setEnginesCondition names a rank "retired" by: excluded by an
// administrator, on a node with no server workload of this system, rendered or left over.
func rankRetired(served map[string]bool, leftover map[string]string, node, state string) bool {
	return state == memberAdminExcluded && !served[node] && leftoverOf(leftover, node) == ""
}

// leftoverUnresolved keys, in leftoverServers' map, a left-over server workload whose Node
// object is gone and that records no control address (made by an operator before
// annServerControlAddr): no rank can be matched to it (no Node name is empty).
const leftoverUnresolved = ""

// leftoverOf is the left-over server workload a rank at node may belong to: the one on
// that node, else one whose node cannot be resolved, which may be any rank's.
func leftoverOf(leftover map[string]string, node string) string {
	if sts := leftover[node]; sts != "" {
		return sts
	}
	return leftover[leftoverUnresolved]
}

// leftoverServers lists the server workloads of this system on nodes it no longer
// selects, keyed by node name and by the node's control address (a rank on a node
// outside the selector is known by its address only). The operator keeps such a
// workload until a human deletes it (daossystem_server.go).
func (r *DaosSystemReconciler) leftoverServers(ctx context.Context, sys *daosv1alpha1.DaosSystem, ns string, status *daosv1alpha1.DaosSystemStatus) (map[string]string, error) {
	stss := &appsv1.StatefulSetList{}
	if err := r.List(ctx, stss, client.InNamespace(ns), client.MatchingLabels{daosv1alpha1.LabelSystem: sys.Name}); err != nil {
		return nil, err
	}
	served := map[string]bool{}
	for _, nc := range status.NodeConfigs {
		if nc.Workload != "" {
			served[nc.Node] = true
		}
	}
	out := map[string]string{}
	for _, sts := range stss.Items {
		// the role is on the selector, not on the object (ensureServer)
		if sts.Spec.Selector == nil || sts.Spec.Selector.MatchLabels[daosv1alpha1.LabelRole] != "server" {
			continue
		}
		node := sts.Spec.Selector.MatchLabels[daosv1alpha1.LabelNode]
		if node == "" || served[node] {
			continue
		}
		out[node] = sts.Name
		// every address the workload recorded while it was served still ties its ranks
		// to it: the engine may be registered under an older one than the Node has now,
		// and the Node may be gone.
		recorded := recordedAddrs(sts.Annotations)
		for _, addr := range recorded {
			out[addr] = sts.Name
		}
		n := &corev1.Node{}
		if err := r.Get(ctx, types.NamespacedName{Name: node}, n); err != nil {
			if apierrors.IsNotFound(err) {
				// one made before that record has none, and then no excluded rank can
				// be told apart from its own.
				if len(recorded) == 0 {
					out[leftoverUnresolved] = sts.Name
				}
				continue
			}
			return nil, err
		}
		if addr := discovery.FromNode(n).ControlAddr; addr != "" {
			out[addr] = sts.Name
		}
	}
	return out, nil
}
