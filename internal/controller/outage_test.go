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

func TestOutageCheck(t *testing.T) {
	resetOutageWarnings()
	t.Cleanup(resetOutageWarnings)
	t0 := time.Date(2026, 12, 17, 0, 18, 0, 0, time.UTC)
	at := func(m int) time.Time { return t0.Add(time.Duration(m) * time.Minute) }
	if since, warn := outageCheck("pool/p", t0, true, time.Time{}); warn || !since.Equal(t0) {
		t.Fatal("an outage counts from when it is first seen, and is not warned about at once")
	}
	if _, warn := outageCheck("pool/p", at(5), true, time.Time{}); warn {
		t.Fatal("not before outageWarnAfter")
	}
	if since, warn := outageCheck("pool/p", at(10), true, time.Time{}); !warn || !since.Equal(t0) {
		t.Fatal("warn once past outageWarnAfter")
	}
	if _, warn := outageCheck("pool/p", at(30), true, time.Time{}); warn {
		t.Fatal("not again inside outageWarnEvery")
	}
	if _, warn := outageCheck("pool/p", at(40), true, time.Time{}); !warn {
		t.Fatal("again after outageWarnEvery while it lasts (6 h with nothing new on a test bed)")
	}
	if _, warn := outageCheck("pool/p", at(41), false, time.Time{}); warn {
		t.Fatal("never while fine")
	}
	if since, warn := outageCheck("pool/p", at(50), true, time.Time{}); warn || !since.Equal(at(50)) {
		t.Fatal("a new outage counts from its own start: a system already not Ready for another reason is not an old outage")
	}
	forgetPool("p")
	if since, _ := outageCheck("pool/p", at(60), true, time.Time{}); !since.Equal(at(60)) {
		t.Fatal("a deleted pool's record is gone")
	}

	// after an operator restart the first look takes the stored condition's time, later looks do not
	resetOutageWarnings()
	if since, warn := outageCheck("pool/q", at(400), true, t0); !since.Equal(t0) || !warn {
		t.Fatal("a 6 h outage stays 6 h old across an operator restart, and is warned about at once")
	}
	outageCheck("pool/q", at(401), false, time.Time{})
	if since, _ := outageCheck("pool/q", at(402), true, t0); !since.Equal(at(402)) {
		t.Fatal("a later outage of an object already looked at counts from when it is seen")
	}
}

func TestPoolUnansweredReadsTheReadyCondition(t *testing.T) {
	st := &daosv1alpha1.DaosPoolStatus{Conditions: []metav1.Condition{{Type: daosv1alpha1.ConditionReady, Status: metav1.ConditionUnknown,
		Reason: "ProbeFailed", Message: "job failed: DeadlineExceeded", LastTransitionTime: metav1.Now()}}}
	reason, _, _, ok := poolUnanswered(st)
	if !ok || reason != "ProbeFailed" {
		t.Fatalf("a failed probe is an unanswered pool: %s %v", reason, ok)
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
