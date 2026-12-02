// SPDX-License-Identifier: Apache-2.0
// Copyright 2026 Gluesys Co., Ltd.

// Package mountprop is the pod mutating webhook that gives application
// containers mountPropagation HostToContainer on DAOS volumes whose
// StorageClass sets remountOnRecover (daos-csi ADR-csi-002 §4, open question 6).
//
// When dfuse for a volume dies and comes back, the CSI node plugin binds the new
// mount over each of the volume's target paths again. A container sees that
// bind only if its volumeMount propagates host mounts into it; without
// HostToContainer the path stays dead until the pod is recreated.
package mountprop

import (
	"context"
	"encoding/json"
	"net/http"
	"sort"
	"strings"

	corev1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"
)

const (
	// Path is where the webhook is served.
	Path = "/mutate-daos-mount-propagation"
	// AnnotationOptOut set to "off" on a pod leaves its mounts as they are.
	AnnotationOptOut = "daos.gluesys.com/mount-propagation"
	// AnnotationInjected lists the volumes the webhook changed, for kubectl.
	AnnotationInjected = "daos.gluesys.com/mount-propagation-injected"
	// remountKey is the StorageClass parameter and volume context key of daos-csi.
	remountKey = "remountOnRecover"
)

// +kubebuilder:rbac:groups="",resources=persistentvolumeclaims;persistentvolumes,verbs=get
// +kubebuilder:rbac:groups=storage.k8s.io,resources=storageclasses,verbs=get

// Handler never denies: every error path admits the pod unchanged (the webhook
// configuration also uses failurePolicy Ignore). A pod without the propagation
// still works; it only loses the path after a dfuse restart, as before.
type Handler struct {
	// Reader reads PVCs, PVs and StorageClasses directly (no cluster-wide cache).
	Reader     client.Reader
	Decoder    admission.Decoder
	DriverName string
}

// Handle implements admission.Handler.
func (h *Handler) Handle(ctx context.Context, req admission.Request) admission.Response {
	pod := &corev1.Pod{}
	if err := h.Decoder.Decode(req, pod); err != nil {
		return admission.Allowed("undecodable pod")
	}
	if pod.Annotations[AnnotationOptOut] == "off" {
		return admission.Allowed("opted out")
	}
	ns := pod.Namespace
	if ns == "" {
		ns = req.Namespace
	}
	vols := h.remountVolumes(ctx, ns, pod)
	if len(vols) == 0 {
		return admission.Allowed("no DAOS volume with remountOnRecover")
	}
	changed := map[string]bool{}
	for _, cs := range [][]corev1.Container{pod.Spec.InitContainers, pod.Spec.Containers} {
		for i := range cs {
			for j := range cs[i].VolumeMounts {
				m := &cs[i].VolumeMounts[j]
				// an explicit choice (None, or Bidirectional on a privileged container) stays
				if vols[m.Name] && m.MountPropagation == nil {
					p := corev1.MountPropagationHostToContainer
					m.MountPropagation = &p
					changed[m.Name] = true
				}
			}
		}
	}
	if len(changed) == 0 {
		return admission.Allowed("mounts already set")
	}
	names := make([]string, 0, len(changed))
	for n := range changed {
		names = append(names, n)
	}
	sort.Strings(names)
	if pod.Annotations == nil {
		pod.Annotations = map[string]string{}
	}
	pod.Annotations[AnnotationInjected] = strings.Join(names, ",")
	logf.FromContext(ctx).V(1).Info("mount propagation HostToContainer", "namespace", ns, "pod", pod.Name, "generateName", pod.GenerateName, "volumes", names)
	raw, err := json.Marshal(pod)
	if err != nil {
		return admission.Errored(http.StatusInternalServerError, err)
	}
	return admission.PatchResponseFromRaw(req.Object.Raw, raw)
}

// remountVolumes returns the pod's volumes served by this driver with
// remountOnRecover "true".
func (h *Handler) remountVolumes(ctx context.Context, ns string, pod *corev1.Pod) map[string]bool {
	out := map[string]bool{}
	for _, v := range pod.Spec.Volumes {
		var on bool
		switch {
		case v.CSI != nil:
			on = v.CSI.Driver == h.DriverName && v.CSI.VolumeAttributes[remountKey] == "true"
		case v.PersistentVolumeClaim != nil:
			on = h.claimRemounts(ctx, ns, v.PersistentVolumeClaim.ClaimName)
		case v.Ephemeral != nil && v.Ephemeral.VolumeClaimTemplate != nil:
			if sc := v.Ephemeral.VolumeClaimTemplate.Spec.StorageClassName; sc != nil {
				on = h.classRemounts(ctx, *sc)
			}
		}
		if on {
			out[v.Name] = true
		}
	}
	return out
}

// claimRemounts follows a bound claim to its PV (whose volume context the CSI
// controller filled from the class at creation), and a pending one to its class.
func (h *Handler) claimRemounts(ctx context.Context, ns, name string) bool {
	var pvc corev1.PersistentVolumeClaim
	if err := h.Reader.Get(ctx, types.NamespacedName{Namespace: ns, Name: name}, &pvc); err != nil {
		return false
	}
	if pvc.Spec.VolumeName != "" {
		var pv corev1.PersistentVolume
		err := h.Reader.Get(ctx, types.NamespacedName{Name: pvc.Spec.VolumeName}, &pv)
		if err == nil {
			return pv.Spec.CSI != nil && pv.Spec.CSI.Driver == h.DriverName && pv.Spec.CSI.VolumeAttributes[remountKey] == "true"
		}
		if !apierrors.IsNotFound(err) {
			return false
		}
	}
	return pvc.Spec.StorageClassName != nil && h.classRemounts(ctx, *pvc.Spec.StorageClassName)
}

func (h *Handler) classRemounts(ctx context.Context, name string) bool {
	var sc storagev1.StorageClass
	if err := h.Reader.Get(ctx, types.NamespacedName{Name: name}, &sc); err != nil {
		return false
	}
	return sc.Provisioner == h.DriverName && sc.Parameters[remountKey] == "true"
}
