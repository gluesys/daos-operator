// SPDX-License-Identifier: Apache-2.0
// Copyright 2026 Gluesys Co., Ltd.

package controller

import (
	"github.com/gluesys/daos-operator/internal/dmg"
	"github.com/gluesys/daos-operator/internal/hostprep"
	"github.com/gluesys/daos-operator/internal/render"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"

	daosv1alpha1 "github.com/gluesys/daos-operator/api/v1alpha1"
)

// A server that exits at start (THP enabled, too little RAM, no space for a file bdev) used to
// show up only as "CrashLoopBackOff"; the reason was in the pod log (CI cluster, 2026-10-04,
// design 13절). The condition must carry the cause.
func TestPodNotReadyMessageCarriesTheCrashCause(t *testing.T) {
	thp := "DAOS Server config loaded from /etc/daos/daos_server.yml\n" +
		"ERROR: failed to create syslogger with priority 24 (severity=NOTICE, facility=DAEMON): Unix syslog delivery error\n" +
		"ERROR: server: code = 623 description = \"transparent hugepage (THP) enabled on storage server, DAOS requires THP to be disabled\"\n" +
		"ERROR: server: code = 623 resolution = \"disable THP by adding 'transparent_hugepage=never'\"\n"
	p := corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "daos-server-n1-0"}, Status: corev1.PodStatus{ContainerStatuses: []corev1.ContainerStatus{{
		State:                corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "CrashLoopBackOff"}},
		LastTerminationState: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: 1, Message: thp}},
	}}}}
	msg := podNotReadyMessage(p)
	for _, want := range []string{"CrashLoopBackOff", "code = 623", "transparent hugepage", "disableTHP"} {
		if !strings.Contains(msg, want) {
			t.Errorf("message %q lacks %q", msg, want)
		}
	}
	if strings.Contains(msg, "resolution") {
		t.Errorf("only the first error line is wanted, got %q", msg)
	}

	// DAOS 2.8.2 reports the same refusal under another code: the hint follows the text
	p.Status.ContainerStatuses[0].LastTerminationState.Terminated.Message = strings.ReplaceAll(thp, "code = 623", "code = 624")
	if msg := podNotReadyMessage(p); !strings.Contains(msg, "code = 624") || !strings.Contains(msg, "disableTHP") {
		t.Errorf("code 624: message %q lacks the code or the hint", msg)
	}

	// no termination message: unchanged wording
	p.Status.ContainerStatuses[0].LastTerminationState = corev1.ContainerState{}
	if got := podNotReadyMessage(p); got != "server pod daos-server-n1-0: CrashLoopBackOff" {
		t.Errorf("without a message: %q", got)
	}
}

func TestCrashCause(t *testing.T) {
	cases := map[string]string{
		"":                                   "",
		"just a line\n":                      "just a line",
		"a\nERROR: first\nERROR: second\n":   "ERROR: first",
		"ERROR: " + strings.Repeat("x", 400): "ERROR: " + strings.Repeat("x", 233) + "…",
	}
	for in, want := range cases {
		if got := crashCause(in); got != want {
			t.Errorf("crashCause(%q) = %q, want %q", in, got, want)
		}
	}
}

// dmg reports a failed format as a top-level "1 host had errors" plus the per-host errors; only
// the count reached the condition, and the fallocate/no-space cause was lost (CI, 2026-10-04).
func TestFormatFailureKeepsHostErrors(t *testing.T) {
	out := `{"response":{"host_errors":{"bdev: code = 302 description = \"NVMe format failed on \\\"/var/daos/bdev0\\\": fallocate \\\"/var/daos/bdev0\\\": no space left on device\"":"192.168.35.31"}},"error":"1 host had errors","status":-1}`
	msg := formatFailure(&dmg.Result{Done: true, Output: out})
	for _, want := range []string{"1 host had errors", "no space left on device", "192.168.35.31"} {
		if !strings.Contains(msg, want) {
			t.Errorf("formatFailure: %q lacks %q", msg, want)
		}
	}
}

// A server pod the scheduler cannot place has no container status; the reason is only in its
// PodScheduled condition. Two systems on one node that together want more hugepages than the
// node has ended as "Pending, not ready" with nothing to say why (case 8).
func TestPodNotReadyMessageSaysWhyItIsUnschedulable(t *testing.T) {
	p := corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "daos2-server-n1-0"}, Status: corev1.PodStatus{Phase: corev1.PodPending,
		Conditions: []corev1.PodCondition{{Type: corev1.PodScheduled, Status: corev1.ConditionFalse, Reason: corev1.PodReasonUnschedulable,
			Message: "0/3 nodes are available: 1 Insufficient hugepages-2Mi, 2 node(s) didn't match Pod's node affinity/selector."}}}}
	want := "server pod daos2-server-n1-0: Unschedulable: 0/3 nodes are available: 1 Insufficient hugepages-2Mi, 2 node(s) didn't match Pod's node affinity/selector.; " + hugepagesHint
	if got := podNotReadyMessage(p); got != want {
		t.Fatalf("got %q\nwant %q", got, want)
	}
}

// A reinstall with another storage layout over the same control_metadata: the init container
// names both layouts and the condition says what to do (#38, lane A 2026-10-21).
func TestPodNotReadyMessageSaysTheLayoutChanged(t *testing.T) {
	layout := "engine 0: control_metadata was formatted for nvme 0000:00:03.0,0000:00:04.0, the config asks for aio /dev/sdb\n"
	p := corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "daos-server-n1-0"}, Status: corev1.PodStatus{
		InitContainerStatuses: []corev1.ContainerStatus{{Name: bdevLayoutContainer,
			State:                corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "CrashLoopBackOff"}},
			LastTerminationState: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: 1, Message: layout}}}},
		ContainerStatuses: []corev1.ContainerStatus{{Name: serverContainer,
			State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "PodInitializing"}}}},
	}}
	msg := podNotReadyMessage(p)
	for _, want := range []string{"storage layout changed", "formatted for nvme 0000:00:03.0,0000:00:04.0", "asks for aio /dev/sdb", "No available SPDK bdevs", "approve the format"} {
		if !strings.Contains(msg, want) {
			t.Errorf("message %q lacks %q", msg, want)
		}
	}

	// the check passed on the next try: the old failure no longer explains the pod
	p.Status.InitContainerStatuses[0].State = corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: 0}}
	if got := podNotReadyMessage(p); got != "server pod daos-server-n1-0: PodInitializing" {
		t.Errorf("after a passed check: %q", got)
	}
}

func TestEngineBdevLayouts(t *testing.T) {
	got := engineBdevLayouts([]render.Engine{
		{Index: 0, BdevClass: "kdev", Bdevs: []string{"/dev/sdb"}},
		{Index: 1, Tiers: []render.Tier{{Class: "nvme", Bdevs: []string{"0000:00:04.0"}}, {Class: "nvme", Bdevs: []string{"0000:00:03.0"}}}},
		{Index: 2, Tiers: []render.Tier{{Class: "nvme", Bdevs: []string{"0000:00:05.0"}}, {Class: "kdev", Bdevs: []string{"/dev/sdc"}}}},
		{Index: 3, BdevClass: "nvme"},
		{Index: 4, BdevClass: "file", Bdevs: []string{"/var/daos/bdev0"}},
	})
	if s := hostprep.FormatBdevLayouts(got); s != "0=aio:/dev/sdb;1=nvme:0000:00:03.0,0000:00:04.0;4=aio:/var/daos/bdev0" {
		t.Errorf("layouts: %s", s)
	}
}

func TestPoolCreateHint(t *testing.T) {
	p := &daosv1alpha1.DaosPool{}
	if h := poolCreateHint(p, "pool create failed: DER_NOSPACE(-1007): No space on storage target"); !strings.Contains(h, "memRatioPercent") {
		t.Errorf("NOSPACE without memRatioPercent: %q", h)
	}
	if h := poolCreateHint(p, "requested NVMe capacity too small"); h != "" {
		t.Errorf("other error: %q", h)
	}
	p.Spec.MemRatioPercent = ptr.To(int32(10))
	if h := poolCreateHint(p, "DER_NOSPACE"); h != "" {
		t.Errorf("memRatioPercent already set: %q", h)
	}
}

func TestContainerCreateHint(t *testing.T) {
	pool := &daosv1alpha1.DaosPool{ObjectMeta: metav1.ObjectMeta{Name: "p"}}
	pool.Status.EnabledRanks = []int32{0}
	c := &daosv1alpha1.DaosContainer{}
	c.Spec.FileOclass, c.Spec.DirOclass = "RP_2GX", "RP_2G1"
	const inval = "failed to create container: DER_INVAL(-1003): Invalid parameters"
	if h := containerCreateHint(c, pool, inval); !strings.Contains(h, "fileOclass RP_2GX needs 2") || !strings.Contains(h, "SX") {
		t.Errorf("one rank, RP_2GX: %q", h)
	}
	if h := containerCreateHint(c, pool, "DER_EXIST"); h != "" {
		t.Errorf("other error: %q", h)
	}
	pool.Status.EnabledRanks = []int32{0, 1, 2}
	if h := containerCreateHint(c, pool, inval); h != "" {
		t.Errorf("three ranks fit RP_2: %q", h)
	}
	c.Spec.FileOclass, c.Spec.DirOclass = "EC_4P2GX", "RP_3G1"
	if h := containerCreateHint(c, pool, inval); !strings.Contains(h, "fileOclass EC_4P2GX needs 6") {
		t.Errorf("EC_4P2 on three ranks: %q", h)
	}
	c.Spec.FileOclass, c.Spec.DirOclass = "SX", "S1"
	pool.Status.EnabledRanks = []int32{0}
	if h := containerCreateHint(c, pool, inval); h != "" {
		t.Errorf("SX/S1 fit one rank: %q", h)
	}
	c.Spec.FileOclass, c.Spec.DirOclass = "RP_2GX", "RP_2G1"
	c.Labels = map[string]string{"app.kubernetes.io/managed-by": "daos-csi"}
	if h := containerCreateHint(c, pool, inval); !strings.Contains(h, "StorageClass parameter oclass RP_2GX needs 2") ||
		!strings.Contains(h, "use oclass SX, dirOclass S1 and rdFac \"0\"") || strings.Contains(h, "fileOclass") {
		t.Errorf("CSI-made container should name StorageClass parameters: %q", h)
	}
	if oclassDomains("ec_2p1g1") != 3 || oclassDomains("RP_3GX") != 3 || oclassDomains("S1") != 0 {
		t.Error("oclassDomains")
	}
}
