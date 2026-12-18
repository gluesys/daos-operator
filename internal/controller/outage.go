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
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrlmetrics "sigs.k8s.io/controller-runtime/pkg/metrics"

	daosv1alpha1 "github.com/gluesys/daos-operator/api/v1alpha1"
)

// Long outages (a GPU test bed, 2026-12-17).
//
// A pool whose probe fails only turns Ready Unknown, and a system with ranks down only turns
// Ready False. Neither changes again while the outage lasts, so nothing new shows: the test bed
// pool sat at Ready=Unknown for 6 h with no event a human would see (Kubernetes keeps events
// for an hour). So past outageWarnAfter the operator sends a Warning event, again every
// outageWarnEvery while it lasts, and exports how long it has lasted as a gauge an alert rule
// can use without parsing conditions:
//
//	daos_operator_pool_unanswered_seconds{pool}   Ready=Unknown because DAOS did not answer
//	daos_operator_system_ranks_down{system}       ranks not joined and not stopped or admin-excluded
//	daos_operator_system_ranks_down_seconds{system}
//
// The seconds count from when this operator process first saw the outage, not from the
// Ready condition's lastTransitionTime: a system already not Ready for another reason (a
// server pod restarting) would otherwise report a rank that just went down as down for hours.
// Only on its first look at an object, after an operator restart, does it take the time of
// the condition stored before that look (outageCheck's hint), and only when that condition
// already described the same outage, so a restart does not start a long outage over.

var (
	outageWarnAfter = 10 * time.Minute
	outageWarnEvery = 30 * time.Minute
)

var (
	poolUnansweredSeconds = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: "daos_operator_pool_unanswered_seconds",
		Help: "How long the pool's Ready condition has been Unknown because DAOS did not answer its query (0 when it answers).",
	}, []string{"pool"})
	systemRanksDown = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: "daos_operator_system_ranks_down",
		Help: "Ranks of the DAOS system that are not joined, not counting ranks stopped or admin-excluded on purpose.",
	}, []string{"system"})
	systemRanksDownSeconds = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: "daos_operator_system_ranks_down_seconds",
		Help: "How long the DAOS system has been not Ready with ranks down (0 otherwise).",
	}, []string{"system"})
)

func init() {
	ctrlmetrics.Registry.MustRegister(poolUnansweredSeconds, systemRanksDown, systemRanksDownSeconds)
}

// the Ready reasons of a pool whose query DAOS did not answer
var poolUnansweredReasons = map[string]bool{"ProbeFailed": true, "QueryError": true, "ManagementUnreachable": true}

var (
	outageMu     sync.Mutex
	outageSince  = map[string]time.Time{} // object key -> outage first seen
	outageWarned = map[string]time.Time{} // object key -> last warning
	outageLooked = map[string]bool{}      // object keys this process has looked at
)

func resetOutageWarnings() {
	outageMu.Lock()
	defer outageMu.Unlock()
	outageSince = map[string]time.Time{}
	outageWarned = map[string]time.Time{}
	outageLooked = map[string]bool{}
}

// outageCheck records whether object key is in an outage now and returns since when, and
// whether to warn about it now (past outageWarnAfter, then every outageWarnEvery). An
// object that is fine again forgets both. hint, when not zero, is when the stored status
// says the outage began; it is used only on this process's first look at the object.
func outageCheck(key string, now time.Time, down bool, hint time.Time) (since time.Time, warn bool) {
	outageMu.Lock()
	defer outageMu.Unlock()
	first := !outageLooked[key]
	outageLooked[key] = true
	if !down {
		delete(outageSince, key)
		delete(outageWarned, key)
		return time.Time{}, false
	}
	since, ok := outageSince[key]
	if !ok {
		since = now
		if first && !hint.IsZero() && hint.Before(now) {
			since = hint
		}
		outageSince[key] = since
	}
	if now.Sub(since) < outageWarnAfter {
		return since, false
	}
	if last, ok := outageWarned[key]; ok && now.Sub(last) < outageWarnEvery {
		return since, false
	}
	outageWarned[key] = now
	return since, true
}

// forgetPool drops a deleted DaosPool's gauge and outage record.
func forgetPool(name string) {
	poolUnansweredSeconds.DeleteLabelValues(name)
	forgetOutage("pool/" + name)
}

// forgetSystem drops a deleted DaosSystem's gauges and outage record.
func forgetSystem(name string) {
	systemRanksDown.DeleteLabelValues(name)
	systemRanksDownSeconds.DeleteLabelValues(name)
	forgetOutage("system/" + name)
}

func forgetOutage(key string) {
	outageMu.Lock()
	defer outageMu.Unlock()
	delete(outageSince, key)
	delete(outageWarned, key)
	delete(outageLooked, key)
}

// poolUnanswered says whether a pool's Ready is Unknown because DAOS did not answer, why, and
// since when the condition says so.
func poolUnanswered(st *daosv1alpha1.DaosPoolStatus) (reason, msg string, since time.Time, ok bool) {
	c := meta.FindStatusCondition(st.Conditions, daosv1alpha1.ConditionReady)
	if c == nil || c.Status != metav1.ConditionUnknown || !poolUnansweredReasons[c.Reason] {
		return "", "", time.Time{}, false
	}
	return c.Reason, c.Message, c.LastTransitionTime.Time, true
}

// systemNotReady says whether a system's Ready is False, whatever the reason (a server pod
// restarting keeps it False with another reason), and its message. since is the condition's
// time when its reason is about ranks (zero otherwise: the ranks may have gone down later).
func systemNotReady(st *daosv1alpha1.DaosSystemStatus) (msg string, since time.Time, ok bool) {
	c := meta.FindStatusCondition(st.Conditions, daosv1alpha1.ConditionReady)
	if c == nil || c.Status != metav1.ConditionFalse {
		return "", time.Time{}, false
	}
	if c.Reason == "RanksNotJoined" || c.Reason == "EnginesDown" {
		since = c.LastTransitionTime.Time
	}
	return c.Message, since, true
}
