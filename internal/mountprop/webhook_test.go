// SPDX-License-Identifier: Apache-2.0
// Copyright 2026 Gluesys Co., Ltd.

package mountprop

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	jsonpatch "github.com/evanphx/json-patch/v5"
	admissionv1 "k8s.io/api/admission/v1"
	corev1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"
)

const driver = "daos.csi.gluesys.com"

func handler(t *testing.T) *Handler {
	t.Helper()
	s := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(s); err != nil {
		t.Fatal(err)
	}
	pv := func(name string, remount bool) *corev1.PersistentVolume {
		attrs := map[string]string{"pool": "p", "container": "c"}
		if remount {
			attrs[remountKey] = "true"
		}
		return &corev1.PersistentVolume{ObjectMeta: metav1.ObjectMeta{Name: name}, Spec: corev1.PersistentVolumeSpec{
			PersistentVolumeSource: corev1.PersistentVolumeSource{CSI: &corev1.CSIPersistentVolumeSource{Driver: driver, VolumeAttributes: attrs}}}}
	}
	claim := func(name, volume string, class *string) *corev1.PersistentVolumeClaim {
		return &corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{Namespace: "app", Name: name},
			Spec: corev1.PersistentVolumeClaimSpec{VolumeName: volume, StorageClassName: class}}
	}
	c := fake.NewClientBuilder().WithScheme(s).WithRuntimeObjects(
		&storagev1.StorageClass{ObjectMeta: metav1.ObjectMeta{Name: "daos-remount"}, Provisioner: driver, Parameters: map[string]string{remountKey: "true"}},
		&storagev1.StorageClass{ObjectMeta: metav1.ObjectMeta{Name: "daos"}, Provisioner: driver},
		&storagev1.StorageClass{ObjectMeta: metav1.ObjectMeta{Name: "other-remount"}, Provisioner: "other.csi", Parameters: map[string]string{remountKey: "true"}},
		pv("pv-on", true), pv("pv-off", false),
		claim("bound-on", "pv-on", ptr.To("daos")), // the PV decides, not today's class
		claim("bound-off", "pv-off", ptr.To("daos-remount")),
		claim("pending-on", "", ptr.To("daos-remount")),
		claim("pending-off", "", ptr.To("daos")),
		claim("foreign", "", ptr.To("other-remount")),
	).Build()
	return &Handler{Reader: c, Decoder: admission.NewDecoder(s), DriverName: driver}
}

func podWith(claims ...string) *corev1.Pod {
	p := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: "app", Name: "w"}}
	var mounts []corev1.VolumeMount
	for _, c := range claims {
		p.Spec.Volumes = append(p.Spec.Volumes, corev1.Volume{Name: c,
			VolumeSource: corev1.VolumeSource{PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: c}}})
		mounts = append(mounts, corev1.VolumeMount{Name: c, MountPath: "/data/" + c})
	}
	p.Spec.InitContainers = []corev1.Container{{Name: "init", Image: "busybox", VolumeMounts: append([]corev1.VolumeMount(nil), mounts...)}}
	p.Spec.Containers = []corev1.Container{{Name: "app", Image: "busybox", VolumeMounts: mounts}}
	return p
}

// admit runs the webhook and returns the pod after its patch.
func admit(t *testing.T, h *Handler, p *corev1.Pod) (*corev1.Pod, admission.Response) {
	t.Helper()
	raw, err := json.Marshal(p)
	if err != nil {
		t.Fatal(err)
	}
	resp := h.Handle(context.Background(), admission.Request{AdmissionRequest: admissionv1.AdmissionRequest{
		Namespace: p.Namespace, Operation: admissionv1.Create, Object: runtime.RawExtension{Raw: raw}}})
	if !resp.Allowed {
		t.Fatalf("the webhook must never deny: %+v", resp.Result)
	}
	if len(resp.Patches) == 0 {
		return p, resp
	}
	pb, err := json.Marshal(resp.Patches)
	if err != nil {
		t.Fatal(err)
	}
	jp, err := jsonpatch.DecodePatch(pb)
	if err != nil {
		t.Fatal(err)
	}
	out, err := jp.Apply(raw)
	if err != nil {
		t.Fatal(err)
	}
	var got corev1.Pod
	if err := json.Unmarshal(out, &got); err != nil {
		t.Fatal(err)
	}
	return &got, resp
}

func propagation(c corev1.Container, vol string) string {
	for _, m := range c.VolumeMounts {
		if m.Name == vol {
			if m.MountPropagation == nil {
				return ""
			}
			return string(*m.MountPropagation)
		}
	}
	return "missing"
}

func TestInjectsOnlyOnRemountVolumesOfThisDriver(t *testing.T) {
	got, _ := admit(t, handler(t), podWith("bound-on", "bound-off", "pending-on", "pending-off", "foreign", "absent"))
	want := map[string]string{"bound-on": "HostToContainer", "pending-on": "HostToContainer", "bound-off": "", "pending-off": "", "foreign": "", "absent": ""}
	for _, c := range append(got.Spec.InitContainers, got.Spec.Containers...) {
		for vol, w := range want {
			if p := propagation(c, vol); p != w {
				t.Errorf("container %s volume %s: propagation %q, want %q", c.Name, vol, p, w)
			}
		}
	}
	if got.Annotations[AnnotationInjected] != "bound-on,pending-on" {
		t.Errorf("injected annotation = %q", got.Annotations[AnnotationInjected])
	}
}

func TestEphemeralAndInlineVolumes(t *testing.T) {
	p := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: "app", Name: "w"}}
	p.Spec.Volumes = []corev1.Volume{
		{Name: "eph", VolumeSource: corev1.VolumeSource{Ephemeral: &corev1.EphemeralVolumeSource{VolumeClaimTemplate: &corev1.PersistentVolumeClaimTemplate{
			Spec: corev1.PersistentVolumeClaimSpec{StorageClassName: ptr.To("daos-remount")}}}}},
		{Name: "inline", VolumeSource: corev1.VolumeSource{CSI: &corev1.CSIVolumeSource{Driver: driver, VolumeAttributes: map[string]string{remountKey: "true"}}}},
	}
	p.Spec.Containers = []corev1.Container{{Name: "app", VolumeMounts: []corev1.VolumeMount{{Name: "eph", MountPath: "/a"}, {Name: "inline", MountPath: "/b"}}}}
	got, _ := admit(t, handler(t), p)
	if propagation(got.Spec.Containers[0], "eph") != "HostToContainer" || propagation(got.Spec.Containers[0], "inline") != "HostToContainer" {
		t.Fatalf("ephemeral and inline volumes must be covered: %+v", got.Spec.Containers[0].VolumeMounts)
	}
}

func TestExplicitPropagationAndOptOutStay(t *testing.T) {
	h := handler(t)
	p := podWith("bound-on")
	none := corev1.MountPropagationNone
	p.Spec.Containers[0].VolumeMounts[0].MountPropagation = &none
	got, _ := admit(t, h, p)
	if propagation(got.Spec.Containers[0], "bound-on") != "None" {
		t.Fatal("an explicit propagation must stay")
	}
	if propagation(got.Spec.InitContainers[0], "bound-on") != "HostToContainer" {
		t.Fatal("containers without a choice still get it")
	}

	p = podWith("bound-on")
	p.Annotations = map[string]string{AnnotationOptOut: "off"}
	got, resp := admit(t, h, p)
	if len(resp.Patches) != 0 || propagation(got.Spec.Containers[0], "bound-on") != "" {
		t.Fatal("the opt-out annotation must leave the pod alone")
	}
}

func TestNoDaosVolumeNoPatch(t *testing.T) {
	p := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: "app", Name: "w"},
		Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "app"}}}}
	if _, resp := admit(t, handler(t), p); len(resp.Patches) != 0 {
		t.Fatalf("no patch expected: %+v", resp.Patches)
	}
}

func TestRecursiveReadOnlyMountIsLeftAlone(t *testing.T) {
	for _, rro := range []corev1.RecursiveReadOnlyMode{corev1.RecursiveReadOnlyEnabled, corev1.RecursiveReadOnlyIfPossible} {
		p := podWith("bound-on")
		p.Spec.InitContainers = nil
		p.Spec.Containers[0].VolumeMounts[0].ReadOnly = true
		p.Spec.Containers[0].VolumeMounts[0].RecursiveReadOnly = ptr.To(rro)
		got, resp := admit(t, handler(t), p)
		m := got.Spec.Containers[0].VolumeMounts[0]
		if len(resp.Patches) != 0 || m.MountPropagation != nil || m.RecursiveReadOnly == nil || *m.RecursiveReadOnly != rro {
			t.Fatalf("recursiveReadOnly %s: the API server refuses it with a propagation; got %+v", rro, m)
		}
	}
}

// A generic ephemeral volume without a class gets the default class when its
// claim is created, after the pod; "" means no class.
func TestEphemeralVolumeOnTheDefaultClass(t *testing.T) {
	eph := func(class *string) *corev1.Pod {
		p := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: "app", Name: "w"}}
		p.Spec.Volumes = []corev1.Volume{{Name: "eph", VolumeSource: corev1.VolumeSource{Ephemeral: &corev1.EphemeralVolumeSource{
			VolumeClaimTemplate: &corev1.PersistentVolumeClaimTemplate{Spec: corev1.PersistentVolumeClaimSpec{StorageClassName: class}}}}}}
		p.Spec.Containers = []corev1.Container{{Name: "app", VolumeMounts: []corev1.VolumeMount{{Name: "eph", MountPath: "/a"}}}}
		return p
	}
	def := func(h *Handler, name string, at time.Time) {
		sc := &storagev1.StorageClass{}
		if err := h.Reader.Get(context.Background(), client.ObjectKey{Name: name}, sc); err != nil {
			t.Fatal(err)
		}
		sc.Annotations = map[string]string{defaultClassKey: "true"}
		sc.CreationTimestamp = metav1.NewTime(at)
		if err := h.Reader.(client.Client).Update(context.Background(), sc); err != nil {
			t.Fatal(err)
		}
	}
	now := time.Now()
	for _, c := range []struct {
		name     string
		defaults map[string]time.Time
		class    *string
		want     string
	}{
		{"no default class", nil, nil, ""},
		{"DAOS remount default", map[string]time.Time{"daos-remount": now}, nil, "HostToContainer"},
		{"explicit empty class", map[string]time.Time{"daos-remount": now}, ptr.To(""), ""},
		{"other driver default", map[string]time.Time{"other-remount": now}, nil, ""},
		{"newest default wins", map[string]time.Time{"daos-remount": now.Add(-time.Hour), "daos": now}, nil, ""},
		// by name alone "daos" would win: only the timestamp picks daos-remount
		{"newest default wins over the name", map[string]time.Time{"daos-remount": now, "daos": now.Add(-time.Hour)}, nil, "HostToContainer"},
	} {
		h := handler(t)
		for n, at := range c.defaults {
			def(h, n, at)
		}
		got, _ := admit(t, h, eph(c.class))
		if p := propagation(got.Spec.Containers[0], "eph"); p != c.want {
			t.Errorf("%s: propagation %q, want %q", c.name, p, c.want)
		}
	}
}
