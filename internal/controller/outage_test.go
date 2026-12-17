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
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	daosv1alpha1 "github.com/gluesys/daos-operator/api/v1alpha1"
)

func TestOutageWarnDue(t *testing.T) {
	resetOutageWarnings()
	t.Cleanup(resetOutageWarnings)
	t0 := time.Date(2026, 12, 17, 0, 18, 0, 0, time.UTC)
	at := func(m int) time.Time { return t0.Add(time.Duration(m) * time.Minute) }
	if outageWarnDue("pool/p", t0, at(5), true) {
		t.Fatal("not before outageWarnAfter")
	}
	if !outageWarnDue("pool/p", t0, at(10), true) {
		t.Fatal("warn once past outageWarnAfter")
	}
	if outageWarnDue("pool/p", t0, at(30), true) {
		t.Fatal("not again inside outageWarnEvery")
	}
	if !outageWarnDue("pool/p", t0, at(40), true) {
		t.Fatal("again after outageWarnEvery while it lasts (6 h with nothing new on a test bed)")
	}
	if outageWarnDue("pool/p", t0, at(41), false) {
		t.Fatal("never while fine")
	}
	t1 := at(50)
	if !outageWarnDue("pool/p", t1, t1.Add(outageWarnAfter), true) {
		t.Fatal("a new outage is warned about from the start again")
	}
}

func TestPoolUnansweredReadsTheReadyCondition(t *testing.T) {
	since := metav1.NewTime(time.Date(2026, 12, 17, 0, 18, 0, 0, time.UTC))
	st := &daosv1alpha1.DaosPoolStatus{Conditions: []metav1.Condition{{Type: daosv1alpha1.ConditionReady, Status: metav1.ConditionUnknown,
		Reason: "ProbeFailed", Message: "job failed: DeadlineExceeded", LastTransitionTime: since}}}
	got, reason, _, ok := poolUnanswered(st)
	if !ok || !got.Equal(since.Time) || reason != "ProbeFailed" {
		t.Fatalf("a failed probe is an unanswered pool since the condition changed: %v %s %v", got, reason, ok)
	}
	st.Conditions[0].Reason = "Probing"
	if _, _, _, ok := poolUnanswered(st); ok {
		t.Fatal("a query still running is not unanswered")
	}
	st.Conditions[0].Status, st.Conditions[0].Reason = metav1.ConditionTrue, "Ready"
	if _, _, _, ok := poolUnanswered(st); ok {
		t.Fatal("a Ready pool answers")
	}
}
