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
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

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
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	daosv1alpha1 "github.com/gluesys/daos-operator/api/v1alpha1"
	"github.com/gluesys/daos-operator/internal/dmg"
)

// DaosPoolReconciler drives `dmg pool ...` through Jobs (#11).
//
// Rules: status mirrors `dmg pool query`; the operator creates a pool that does
// not exist, extends it to newly listed ranks, and rewrites the ACL when
// spec.acl changes. It never shrinks, never re-creates a pool that vanished
// (that is data loss to be looked at by a human), and destroys a pool on
// DaosPool deletion only when daos.gluesys.com/destroy-approved=true is set --
// otherwise the DAOS pool is kept and an Event says so.
type DaosPoolReconciler struct {
	client.Client
	Scheme           *runtime.Scheme
	Dmg              dmg.Runner
	Recorder         record.EventRecorder
	DisableProbeHold bool
}

const (
	poolRequeueIdle   = 60 * time.Second
	poolRequeueOp     = 10 * time.Second
	poolRequeueWait   = 30 * time.Second
	poolRequeueFailed = 5 * time.Minute
	// poolQueryTimeout bounds the full pool query. While a rank of a self_heal none pool is
	// down its targets stay in the pool map and the space query waits on them until dmg's
	// own 5 min deadline, every probe; `dmg pool query -t` still answers in seconds
	// (lane A, 2026-10-22).
	poolQueryTimeout = 60

	// A destroy hangs, with no output, while a rank holding the pool is down;
	// left alone the operator re-ran it every 10 minutes for days without a word
	// (#36). It is cut short, counted, and after destroyStallAfter failures
	// reported as DestroyStalled and retried only slowly.
	destroyDeadlineSeconds = 240
	destroyStallAfter      = 3
	destroyStalledRetry    = 30 * time.Minute
	aclFilePath            = "/tmp/daos-acl"
	controlConfigPath      = "/etc/daos/daos_control.yml"

	opCreate  = "create"
	opExtend  = "extend"
	opACL     = "acl"
	opDestroy = "destroy"
	opHeal    = "heal"    // daos cont set-prop status:healthy
	opRestore = "restore" // dfuse --snap-epoch, cp -a into a new container
	opQuota   = "quota"   // daos cont set-prop space_limit (extended edition)
	// opReintMode sets the reintegration property back to the one the spec pins
	opReintMode = "reintmode"
	// opSelfHeal sets self_heal back to the one profile kvcache pins
	opSelfHeal = "selfheal"
)

// +kubebuilder:rbac:groups=daos.gluesys.com,resources=daospools,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=daos.gluesys.com,resources=daospools/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=daos.gluesys.com,resources=daospools/finalizers,verbs=update
// +kubebuilder:rbac:groups="",resources=persistentvolumes,verbs=get;list;watch

// poolLabel is the DAOS label the pool is known by. spec.label counts only for
// an external pool (the CRD refuses it otherwise): a managed pool is always
// metadata.name, unique cluster-wide, so a destroy can only reach its own pool.
func poolLabel(pool *daosv1alpha1.DaosPool) string {
	if pool.Spec.External && pool.Spec.Label != "" {
		return pool.Spec.Label
	}
	return pool.Name
}

func poolKey(pool *daosv1alpha1.DaosPool) string { return "pool/" + pool.Name }

func aclHash(entries []string) string {
	if len(entries) == 0 {
		return ""
	}
	h := sha256.Sum256([]byte(strings.Join(entries, "\n")))
	return hex.EncodeToString(h[:8])
}

func ranksCSV(ranks []int32) string {
	s := make([]string, 0, len(ranks))
	for _, r := range ranks {
		s = append(s, strconv.Itoa(int(r)))
	}
	return strings.Join(s, ",")
}

// missingRanks returns want minus have, sorted.
func missingRanks(want, have []int32) []int32 {
	seen := map[int32]bool{}
	for _, r := range have {
		seen[r] = true
	}
	var out []int32
	for _, r := range want {
		if !seen[r] {
			out = append(out, r)
			seen[r] = true
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i] < out[j] })
	return out
}

// systemFor loads the DaosSystem a pool/container belongs to and its namespace.
func systemFor(ctx context.Context, c client.Client, name string) (*daosv1alpha1.DaosSystem, string, error) {
	sys := &daosv1alpha1.DaosSystem{}
	if err := c.Get(ctx, types.NamespacedName{Name: name}, sys); err != nil {
		return nil, "", err
	}
	ns := sys.Spec.Namespace
	if ns == "" {
		ns = "daos-system"
	}
	return sys, ns, nil
}

func (r *DaosPoolReconciler) event(obj runtime.Object, typ, reason, msg string) {
	if r.Recorder != nil {
		r.Recorder.Event(obj, typ, reason, msg)
	}
}

// opSpec builds the Job for one operation deterministically from the spec, so a
// poll after an operator restart finds the same Job name.
func (r *DaosPoolReconciler) opSpec(pool *daosv1alpha1.DaosPool, sys *daosv1alpha1.DaosSystem, ns, op string) dmg.RunSpec {
	label := poolLabel(pool)
	spec := dmg.RunSpec{
		Owner: pool, Namespace: ns, Name: jobName("pool", pool.Name, "dmg-"+op),
		Image: sys.Spec.Images.Admin, ControlConfigMap: sys.Name + "-control",
		NodeSelector: jobNodeSelector(sys), Tolerations: sys.Spec.Tolerations, ImagePullSecrets: sys.Spec.ImagePullSecrets,
		Labels:      map[string]string{daosv1alpha1.LabelSystem: sys.Name, daosv1alpha1.LabelPool: pool.Name},
		CertsSecret: adminCertsSecret(sys), CertsFiles: adminCertFiles(),
	}
	base := []string{"dmg", "-o", controlConfigPath, "-j"}
	switch op {
	case "query":
		// spec.label may change until the pool is seen (fixing a typo in an external
		// pool's label): a query of the old label still running must not be read as
		// the answer for the new one. The Job keeps its name (a label-derived name
		// could equal another pool's) and records the label it asks for instead
		spec.Identity = "label=" + label
		spec.Args = []string{"pool", "query", "--show-enabled", label}
		spec.FirstTimeoutSeconds = poolQueryTimeout
		spec.Fallback = []string{"pool", "query", "-t", "--show-enabled", label}
		spec.Then = []string{"pool", "get-prop", label, "reintegration,self_heal"}
	case opCreate:
		props := []string{fmt.Sprintf("rd_fac:%d", redundancyFactor(pool))}
		keys := make([]string, 0, len(pool.Spec.Properties))
		for k := range pool.Spec.Properties {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			props = append(props, k+":"+pool.Spec.Properties[k])
		}
		if _, set := pool.Spec.Properties["reintegration"]; !set && reintegrationMode(pool) == "incremental" {
			props = append(props, "reintegration:incremental")
		}
		// dmg parses sizes with humanize; plain bytes avoid Gi/GiB ambiguity
		args := []string{"pool", "create", "-z", fmt.Sprintf("%dB", pool.Spec.Size.Value()), "-P", strings.Join(props, ",")}
		if r := pool.Spec.MemRatioPercent; r != nil {
			args = append(args, fmt.Sprintf("--mem-ratio=%d%%", *r))
		}
		if pool.Spec.Profile == daosv1alpha1.PoolProfileKVCache {
			if t := kvcacheTierRatio(pool, sys); t > 0 {
				args = append(args, fmt.Sprintf("--tier-ratio=%d", t))
			}
		}
		if len(pool.Spec.Ranks) > 0 {
			args = append(args, "-r", ranksCSV(pool.Spec.Ranks))
		}
		if len(pool.Spec.ACL) > 0 {
			args = append(args, "-a", aclFilePath)
		}
		args = append(args, label)
		spec.Command = dmg.WithACLFile(pool.Spec.ACL, aclFilePath, append(base, args...))
	case opExtend:
		spec.Args = []string{"pool", "extend", "--ranks=" + ranksCSV(missingRanks(pool.Spec.Ranks, pool.Status.EnabledRanks)), label}
	case opReintMode:
		want, _ := pinnedReintegration(pool)
		spec.Args = []string{"pool", "set-prop", label, "reintegration:" + want}
	case opSelfHeal:
		want, _ := pinnedSelfHeal(pool)
		spec.Args = []string{"pool", "set-prop", label, "self_heal:" + want}
	case opACL:
		spec.Command = dmg.WithACLFile(pool.Spec.ACL, aclFilePath, append(base, "pool", "overwrite-acl", "-a", aclFilePath, label))
	case opDestroy:
		spec.Args = []string{"pool", "destroy", "--recursive", label}
		spec.DeadlineSeconds = destroyDeadlineSeconds
	}
	return spec
}

// Reconcile drives one DaosPool.
func (r *DaosPoolReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	log := logf.FromContext(ctx)
	pool := &daosv1alpha1.DaosPool{}
	if err := r.Get(ctx, req.NamespacedName, pool); err != nil {
		if apierrors.IsNotFound(err) {
			forgetPool(req.Name)
		}
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	status := *pool.Status.DeepCopy()
	setC := func(v metav1.ConditionStatus, reason, msg string) {
		meta.SetStatusCondition(&status.Conditions, metav1.Condition{Type: daosv1alpha1.ConditionReady, Status: v, Reason: reason, Message: msg, ObservedGeneration: pool.Generation})
	}
	// deleting an external DaosPool only releases the reference: it needs neither
	// dmg nor the DaosSystem, which may already be gone
	if !pool.DeletionTimestamp.IsZero() && pool.Spec.External {
		return r.finalize(ctx, pool, nil, "", status)
	}
	if r.Dmg == nil {
		setC(metav1.ConditionUnknown, "NoRunner", "operator started without a dmg runner")
		return r.updateStatus(ctx, pool, status, 0)
	}
	sys, ns, err := systemFor(ctx, r.Client, pool.Spec.SystemRef)
	if err != nil {
		if apierrors.IsNotFound(err) {
			setC(metav1.ConditionFalse, "SystemNotFound", "DaosSystem "+pool.Spec.SystemRef+" does not exist")
			return r.updateStatus(ctx, pool, status, poolRequeueWait)
		}
		return ctrl.Result{}, err
	}

	if pool.DeletionTimestamp.IsZero() && !controllerutil.ContainsFinalizer(pool, daosv1alpha1.FinalizerPool) {
		controllerutil.AddFinalizer(pool, daosv1alpha1.FinalizerPool)
		return ctrl.Result{Requeue: true}, r.Update(ctx, pool)
	}
	if !pool.DeletionTimestamp.IsZero() {
		return r.finalize(ctx, pool, sys, ns, status)
	}
	if !sys.Status.Formatted {
		setC(metav1.ConditionFalse, "SystemNotFormatted", "DaosSystem "+sys.Name+" is not formatted yet")
		return r.updateStatus(ctx, pool, status, poolRequeueWait)
	}

	setDegraded(pool, sys, &status)

	// an operation in flight: poll only that Job. Not for an external pool: one
	// started before spec.external was set is no longer followed (polling a Job
	// that is gone would start it again).
	if status.Operation != "" && pool.Spec.External {
		r.event(pool, corev1.EventTypeWarning, "OperationAbandoned", "dmg pool "+opCommand(status.Operation)+
			" was in flight when spec.external was set; the operator no longer follows it")
		status.Operation = ""
	}
	if status.Operation != "" {
		return r.pollOp(ctx, pool, sys, ns, status)
	}

	// probe
	if !r.DisableProbeHold {
		if wait := holdFor(poolKey(pool)); wait > 0 {
			return ctrl.Result{RequeueAfter: wait}, nil
		}
	}
	res, err := r.Dmg.Run(ctx, r.opSpec(pool, sys, ns, "query"))
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("pool query job: %w", err)
	}
	if !res.Done {
		if meta.FindStatusCondition(status.Conditions, daosv1alpha1.ConditionReady) == nil {
			setC(metav1.ConditionUnknown, "Probing", "dmg pool query is running")
		}
		return r.updateStatus(ctx, pool, status, poolRequeueOp)
	}
	if !r.DisableProbeHold {
		setHold(poolKey(pool), poolRequeueWait)
	}
	env, perr := parseResult(res)
	if perr != nil {
		setC(metav1.ConditionUnknown, "ProbeFailed", perr.Error())
		return r.updateStatus(ctx, pool, status, poolRequeueWait)
	}
	healthOnly := false
	if env.Error != nil && dmg.Classify(*env.Error) == dmg.ErrTimeout {
		if h := fallbackAnswer(res.Output); h != nil {
			env, healthOnly = h, true
		}
	}
	if env.Error != nil {
		switch dmg.Classify(*env.Error) {
		case dmg.ErrNotFound:
			if pool.Spec.External {
				msg := fmt.Sprintf("pool %s does not exist in DAOS system %s; spec.external: the operator does not create it. "+
					"Create it where it is managed (FlexA console, dmg pool create), or fix spec.label", poolLabel(pool), sys.Name)
				if status.UUID != "" {
					msg = fmt.Sprintf("pool %s (uuid %s) no longer exists in DAOS system %s; spec.external: the operator does not "+
						"re-create it", poolLabel(pool), status.UUID, sys.Name)
				}
				setC(metav1.ConditionFalse, "ExternalPoolNotFound", msg)
				return r.updateStatus(ctx, pool, status, poolRequeueWait)
			}
			if status.UUID != "" {
				// never silently re-create: an existing pool that disappeared is data loss
				setC(metav1.ConditionFalse, "PoolMissing", fmt.Sprintf("pool %s (uuid %s) no longer exists in DAOS; delete and re-create the DaosPool to make a new, empty pool", poolLabel(pool), status.UUID))
				return r.updateStatus(ctx, pool, status, poolRequeueIdle)
			}
			if c := meta.FindStatusCondition(status.Conditions, daosv1alpha1.ConditionReady); c != nil && c.Reason == "CreateFailed" && status.ObservedGeneration == pool.Generation {
				return r.updateStatus(ctx, pool, status, poolRequeueFailed) // wait for a spec change
			}
			return r.startOp(ctx, pool, sys, ns, status, opCreate)
		case dmg.ErrUnreachable:
			setC(metav1.ConditionUnknown, "ManagementUnreachable", *env.Error)
		default:
			setC(metav1.ConditionUnknown, "QueryError", *env.Error)
		}
		return r.updateStatus(ctx, pool, status, poolRequeueWait)
	}
	info, err := dmg.PoolQuery(env)
	if err != nil {
		setC(metav1.ConditionUnknown, "ProbeFailed", err.Error())
		return r.updateStatus(ctx, pool, status, poolRequeueWait)
	}
	// when dmg answered, not now: a result read after an operator restart is minutes old (2026-10-09)
	now := metav1.NewTime(res.QueriedAt(time.Now()))
	status.UUID, status.State, status.RebuildState, status.DisabledTargets = info.UUID, info.State, info.Rebuild.State, info.DisabledTargets
	status.Label = poolLabel(pool)
	if !healthOnly { // the health-only answer carries no space: keep the last full answer's
		status.TotalBytes, status.FreeBytes = info.Totals()
	}
	status.EnabledRanks = dmg.Ranks(info.EnabledRanks)
	status.LastQueryTime = &now
	if mode, ok := queriedProp(res.Output, "reintegration"); ok {
		status.ReintegrationMode = mode
	}
	if heal, ok := queriedProp(res.Output, "self_heal"); ok {
		status.SelfHeal = heal
	}
	// space: one number that decides for every container and PV in this pool.
	// Reported on every successful query, even when an operation follows.
	r.checkSpace(ctx, pool, &status)

	// The pool answering to this label may not be the one the spec describes:
	// re-applying a name while the old pool is still being destroyed adopts the
	// old one (3Ti spec, 404 GB pool -- 2026-09-28), and a pool created by hand
	// or by an older spec keeps its original size because the operator never
	// resizes. DAOS keeps a slice of the request for itself (a 10 GiB request
	// reports ~7.5 GiB usable) and extending only grows it, so only a pool less
	// than half the size asked for is reported (#31).
	//
	// This is reported on its own condition and does NOT take the pool out of
	// service. The data path is fine -- containers and PVs in it keep working --
	// and flipping Ready would stop every S3Service that waits on it.
	sizeMismatch := ""
	if want := pool.Spec.Size.Value(); want > 0 && status.TotalBytes > 0 && status.TotalBytes*2 < want {
		sizeMismatch = fmt.Sprintf("pool %q is %s but spec.size asks for %s; the operator never resizes a pool, so this "+
			"resource is not describing what exists. Causes seen: the name was re-applied while the old pool was still "+
			"being destroyed, or the pool predates this spec. Destroy it and let the operator create it, or set "+
			"spec.size to what is there", status.Label, humanBytes(status.TotalBytes), humanBytes(want))
	}
	// an external pool is only compared: ranks the spec lists that the pool does not span
	// are reported, not extended to
	ranksMismatch := ""
	if pool.Spec.External && len(pool.Spec.Ranks) > 0 && len(status.EnabledRanks) > 0 {
		if miss := missingRanks(pool.Spec.Ranks, status.EnabledRanks); len(miss) > 0 {
			ranksMismatch = fmt.Sprintf("pool %q does not span ranks %s that spec.ranks lists; spec.external: the operator does not "+
				"extend it. Extend it where it is managed, or fix spec.ranks", status.Label, ranksCSV(miss))
		}
	}
	setMismatch := func() {
		st, reason := metav1.ConditionFalse, "Matches"
		msg := "pool size is within what spec.size asks for"
		switch {
		case sizeMismatch != "" && ranksMismatch != "":
			st, reason, msg = metav1.ConditionTrue, "SizeAndRanksMismatch", sizeMismatch+"; "+ranksMismatch
		case sizeMismatch != "":
			st, reason, msg = metav1.ConditionTrue, "SizeMismatch", sizeMismatch
		case ranksMismatch != "":
			st, reason, msg = metav1.ConditionTrue, "RanksMismatch", ranksMismatch
		}
		meta.SetStatusCondition(&status.Conditions, metav1.Condition{Type: daosv1alpha1.ConditionSpecMismatch,
			Status: st, Reason: reason, Message: msg, ObservedGeneration: pool.Generation})
	}
	setMismatch()

	if healthOnly {
		// an operation would wait on the same down rank; report and come back
		msg := fmt.Sprintf("state %s, rebuild %s, %d ranks, dead ranks %v; dmg pool query did not answer within %d s, so this is "+
			"its health-only form (-t): space is from the last full answer. A rank down in a self_heal none pool stays in "+
			"the pool map and the space query waits on it", info.State, info.Rebuild.State, len(status.EnabledRanks),
			dmg.Ranks(info.DeadRanks), poolQueryTimeout)
		if info.State == "Ready" {
			setC(metav1.ConditionTrue, "ReadyHealthOnly", msg)
		} else {
			setC(metav1.ConditionFalse, "State"+info.State, msg)
		}
		return r.updateStatus(ctx, pool, status, poolRequeueIdle)
	}

	if pool.Spec.External {
		// read only: no extend, ACL, property or any other dmg pool operation
		if info.State == "Ready" {
			msg := fmt.Sprintf("state %s, rebuild %s, %d ranks; external pool, read only", info.State, info.Rebuild.State, len(status.EnabledRanks))
			if sizeMismatch != "" || ranksMismatch != "" {
				msg += "; spec does not match this pool (see the SpecMismatch condition)"
			}
			setC(metav1.ConditionTrue, "Ready", msg)
		} else {
			setC(metav1.ConditionFalse, "State"+info.State, fmt.Sprintf("dmg reports state %s (rebuild %s, %d disabled targets); external pool, read only",
				info.State, info.Rebuild.State, info.DisabledTargets))
		}
		return r.updateStatus(ctx, pool, status, poolRequeueIdle)
	}

	// drift -> at most one operation per pass; a failed operation is not retried
	// until the spec changes
	failedForThisSpec := func(reason string) bool {
		c := meta.FindStatusCondition(status.Conditions, daosv1alpha1.ConditionReady)
		return c != nil && c.Reason == reason && status.ObservedGeneration == pool.Generation
	}
	if len(pool.Spec.Ranks) > 0 && len(status.EnabledRanks) > 0 && len(missingRanks(pool.Spec.Ranks, status.EnabledRanks)) > 0 && !failedForThisSpec("ExtendFailed") {
		pool.Status.EnabledRanks = status.EnabledRanks // opSpec reads it
		return r.startOp(ctx, pool, sys, ns, status, opExtend)
	}
	if h := aclHash(pool.Spec.ACL); h != "" && h != status.AppliedACLHash && !failedForThisSpec("ACLFailed") {
		return r.startOp(ctx, pool, sys, ns, status, opACL)
	}
	if want, pinned := pinnedReintegration(pool); pinned && status.ReintegrationMode != "" && status.ReintegrationMode != want && !failedForThisSpec("ReintmodeFailed") {
		r.event(pool, corev1.EventTypeWarning, "ReintegrationModeDrift", fmt.Sprintf("pool %s has reintegration:%s but the DaosPool pins %s; setting it back",
			poolLabel(pool), status.ReintegrationMode, want))
		return r.startOp(ctx, pool, sys, ns, status, opReintMode)
	}
	// self_heal cannot be given at create (DER_INVAL), so a kvcache pool is
	// born with DAOS's default and set here on its first query; the same path
	// sets it back if someone changes it.
	if want, pinned := pinnedSelfHeal(pool); pinned && status.SelfHeal != "" && status.SelfHeal != want && !failedForThisSpec("SelfhealFailed") {
		if pool.Status.SelfHeal != "" { // known before: someone changed it, not a new pool
			r.event(pool, corev1.EventTypeWarning, "SelfHealDrift", fmt.Sprintf("pool %s has self_heal:%s but profile kvcache pins %s; setting it back",
				poolLabel(pool), status.SelfHeal, want))
		}
		return r.startOp(ctx, pool, sys, ns, status, opSelfHeal)
	}
	if info.State == "Ready" {
		msg := fmt.Sprintf("state %s, rebuild %s, %d ranks", info.State, info.Rebuild.State, len(status.EnabledRanks))
		if sizeMismatch != "" {
			msg += "; spec does not match this pool (see the SpecMismatch condition)"
		}
		setC(metav1.ConditionTrue, "Ready", msg)
	} else {
		setC(metav1.ConditionFalse, "State"+info.State, fmt.Sprintf("dmg reports state %s (rebuild %s, %d disabled targets)", info.State, info.Rebuild.State, info.DisabledTargets))
	}
	log.Info("pool", "name", pool.Name, "state", info.State, "ranks", len(status.EnabledRanks))
	return r.updateStatus(ctx, pool, status, poolRequeueIdle)
}

// checkSpace sets usedPercent and the SpaceLow condition, and emits an Event
// when the answer changes (not on every poll). The same Event goes to every PVC
// whose volume lives in this pool (syncClaims): DAOS enforces capacity per
// pool, so a nearly full pool is a nearly full volume for each of them, and a
// user who can only see their own namespace never sees the DaosPool.
func (r *DaosPoolReconciler) checkSpace(ctx context.Context, pool *daosv1alpha1.DaosPool, status *daosv1alpha1.DaosPoolStatus) {
	threshold := int32(85)
	if pool.Spec.SpaceWarningPercent != nil {
		threshold = *pool.Spec.SpaceWarningPercent
	}
	if status.TotalBytes <= 0 {
		status.UsedPercent = 0
		return
	}
	used := status.TotalBytes - status.FreeBytes
	status.UsedPercent = int32(used * 100 / status.TotalBytes)
	msg := fmt.Sprintf("%d%% used (%s of %s), %s free; DAOS enforces capacity per pool, so this applies to every container in it",
		status.UsedPercent, humanBytes(used), humanBytes(status.TotalBytes), humanBytes(status.FreeBytes))
	if threshold <= 0 {
		// Turning the check off ends any warning: PVCs already told get PoolSpaceRecovered
		// (kept in SpaceLowClaims until that is delivered).
		meta.RemoveStatusCondition(&status.Conditions, daosv1alpha1.ConditionSpaceLow)
		r.syncClaims(ctx, pool, status, false, "space warning turned off (spaceWarningPercent: 0); "+msg)
		return
	}
	was := meta.IsStatusConditionTrue(status.Conditions, daosv1alpha1.ConditionSpaceLow)
	low := status.UsedPercent >= threshold
	if low {
		meta.SetStatusCondition(&status.Conditions, metav1.Condition{Type: daosv1alpha1.ConditionSpaceLow, Status: metav1.ConditionTrue,
			Reason: "AboveThreshold", Message: msg, ObservedGeneration: pool.Generation})
		if !was {
			r.event(pool, corev1.EventTypeWarning, "PoolSpaceLow", msg)
		}
	} else {
		meta.SetStatusCondition(&status.Conditions, metav1.Condition{Type: daosv1alpha1.ConditionSpaceLow, Status: metav1.ConditionFalse,
			Reason: "BelowThreshold", Message: msg, ObservedGeneration: pool.Generation})
		if was {
			r.event(pool, corev1.EventTypeNormal, "PoolSpaceRecovered", msg)
		}
	}
	r.syncClaims(ctx, pool, status, low, msg)
}

// csiPoolUUIDAttr is the volume attribute daos-csi puts on every PV it provisions
// (VolumeContext "poolUUID"). Matching on the UUID, not the pool label, keeps a
// re-created pool with the same label from inheriting the old pool's claims.
const csiPoolUUIDAttr = "poolUUID"

// syncClaims repeats the pool space Events on the PVCs bound to CSI volumes in
// the pool. status.SpaceLowClaims remembers which ones were warned (PV and PVC
// UID, so a PV re-bound to a new PVC counts as new), so a PVC bound while the
// pool is already low is warned on the next poll, and a PV list
// that fails is simply tried again on the next poll. Best effort otherwise: the
// Event on the DaosPool itself is already recorded.
func (r *DaosPoolReconciler) syncClaims(ctx context.Context, pool *daosv1alpha1.DaosPool, status *daosv1alpha1.DaosPoolStatus, low bool, msg string) {
	if r.Recorder == nil || status.UUID == "" || (!low && len(status.SpaceLowClaims) == 0) {
		return
	}
	var pvs corev1.PersistentVolumeList
	if err := r.List(ctx, &pvs); err != nil {
		logf.FromContext(ctx).Info("pool space event not copied to claims yet: listing PVs failed", "pool", pool.Name, "err", err.Error())
		return
	}
	warned := map[daosv1alpha1.SpaceLowClaim]bool{}
	for _, c := range status.SpaceLowClaims {
		warned[c] = true
	}
	var now []daosv1alpha1.SpaceLowClaim
	for i := range pvs.Items {
		pv := &pvs.Items[i]
		if pv.Spec.CSI == nil || pv.Spec.CSI.VolumeAttributes[csiPoolUUIDAttr] != status.UUID {
			continue
		}
		// A ClaimRef alone can be a pre-binding reservation; only a Bound PV is in use.
		if pv.Spec.ClaimRef == nil || pv.Status.Phase != corev1.VolumeBound {
			continue
		}
		key := daosv1alpha1.SpaceLowClaim{Volume: pv.Name, ClaimUID: string(pv.Spec.ClaimRef.UID)}
		typ, reason := corev1.EventTypeWarning, "PoolSpaceLow"
		if low {
			now = append(now, key)
			if warned[key] {
				continue
			}
		} else {
			if !warned[key] {
				continue
			}
			typ, reason = corev1.EventTypeNormal, "PoolSpaceRecovered"
		}
		ref := pv.Spec.ClaimRef
		claim := &corev1.PersistentVolumeClaim{
			TypeMeta:   metav1.TypeMeta{APIVersion: "v1", Kind: "PersistentVolumeClaim"},
			ObjectMeta: metav1.ObjectMeta{Name: ref.Name, Namespace: ref.Namespace, UID: ref.UID},
		}
		r.Recorder.Eventf(claim, typ, reason, "DAOS pool %s (volume %s): %s", pool.Name, pv.Name, msg)
	}
	sort.Slice(now, func(i, j int) bool { return now[i].Volume < now[j].Volume })
	status.SpaceLowClaims = now
}

// humanBytes formats a byte count for humans reading conditions.
func humanBytes(b int64) string {
	const unit = 1024
	if b < unit {
		return fmt.Sprintf("%d B", b)
	}
	div, exp := int64(unit), 0
	for n := b / unit; n >= unit; n /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %ciB", float64(b)/float64(div), "KMGTPE"[exp])
}

// setDegraded reports, for a kvcache pool, whether a rank it spans is down.
// It reads the DaosSystem's membership rather than dmg pool query, which does
// not answer while a rank of an rd_fac 0, self_heal none pool is down (hub
// 1f09478a §2.3). What it means differs by redundancy, so the message says it.
func setDegraded(pool *daosv1alpha1.DaosPool, sys *daosv1alpha1.DaosSystem, status *daosv1alpha1.DaosPoolStatus) {
	if pool.Spec.Profile != daosv1alpha1.PoolProfileKVCache || status.UUID == "" || len(sys.Status.Ranks) == 0 {
		return
	}
	span := map[int32]bool{}
	for _, r := range status.EnabledRanks {
		span[r] = true
	}
	var down []string
	for _, r := range sys.Status.Ranks {
		// status.ranks carries dmg's lower-case states ("joined", "excluded")
		if (len(span) == 0 || span[r.Rank]) && !strings.EqualFold(r.State, "joined") {
			down = append(down, fmt.Sprintf("%d (%s)", r.Rank, r.State))
		}
	}
	c := metav1.Condition{Type: daosv1alpha1.ConditionDegraded, Status: metav1.ConditionFalse, Reason: "AllRanksJoined",
		Message: "every rank the pool spans is Joined", ObservedGeneration: pool.Generation}
	if len(down) > 0 {
		c.Status, c.Reason = metav1.ConditionTrue, "RanksDown"
		if kvcacheRedundancy(pool) == "ec" {
			c.Message = "rank " + strings.Join(down, ", ") + " not Joined: the cache is served degraded and DAOS rebuilds " +
				"that rank's share; once it is back, reintegrate it (dmg pool reintegrate)"
		} else {
			c.Message = "rank " + strings.Join(down, ", ") + " not Joined: blocks on it are misses until it returns, and a " +
				"client that starts now cannot connect to the pool until then (running clients are unaffected)"
		}
	}
	meta.SetStatusCondition(&status.Conditions, c)
}

// minMetaPerTarget is the smallest metadata blob a target accepts under
// MD-on-SSD: "Meta blob size(83886080) is less than minimal size(134217728)"
// from bio_mc_create, lane A 2026-10-16 (a 14 GiB pool on 12 targets with the
// default 6 % tier ratio).
const minMetaPerTarget = 128 << 20

// kvcacheTierRatio is the metadata tier percentage that gives every target at
// least minMetaPerTarget, or 0 to leave DAOS's default (6 %) alone: when the
// default already suffices, when the target count is not known yet, or when
// even 100 % would not (DAOS then refuses the create and says why). A cache
// pool is often small, which is where the default fails.
//
// Rounding up is conservative: DAOS rounds the per-target blob up as well
// (14 GiB x 6 % / 12 targets is 71.7 MiB; it reported 80 MiB). The data tier
// has its own floor -- 1 GiB of NVMe per target on lane A ("requested NVMe
// capacity too small (min 1.0 GiB per target)") -- which a larger ratio eats
// into; DAOS reports that case itself, with the size it would accept.
func kvcacheTierRatio(pool *daosv1alpha1.DaosPool, sys *daosv1alpha1.DaosSystem) int {
	ranks := len(pool.Spec.Ranks)
	if ranks == 0 {
		ranks = len(sys.Status.Ranks)
	}
	perRank := int32(0)
	for _, e := range sys.Spec.Engines {
		if e.Targets > perRank {
			perRank = e.Targets
		}
	}
	size := pool.Spec.Size.Value()
	if ranks == 0 || perRank == 0 || size <= 0 {
		return 0
	}
	need := int64(minMetaPerTarget) * int64(ranks) * int64(perRank) * 100
	pct := int((need + size - 1) / size)
	if pct <= 6 || pct >= 100 {
		return 0
	}
	return pct
}

// redundancyFactor is the rd_fac a pool is created with: profile kvcache's
// (none: 0, ec: 1), else spec.redundancyFactor, else 2. Validation keeps an
// explicit redundancyFactor in agreement with the profile.
func redundancyFactor(pool *daosv1alpha1.DaosPool) int32 {
	if pool.Spec.Profile == daosv1alpha1.PoolProfileKVCache {
		if kvcacheRedundancy(pool) == "ec" {
			return 1
		}
		return 0
	}
	if pool.Spec.RedundancyFactor != nil {
		return *pool.Spec.RedundancyFactor
	}
	return 2
}

func kvcacheRedundancy(pool *daosv1alpha1.DaosPool) string {
	if pool.Spec.KVCache != nil && pool.Spec.KVCache.Redundancy != "" {
		return pool.Spec.KVCache.Redundancy
	}
	return "none"
}

// pinnedSelfHeal is the self_heal property the operator keeps a pool on: none
// for profile kvcache without redundancy. Excluding a rank of an rd_fac 0 pool
// loses its data and needs a reintegrate; leaving it in the map makes the
// rank's blocks misses while it is down and hits again when it returns. The
// price, measured: a new pool connect waits until the rank is back, and space
// freed by punch or overwrite is not reclaimed meanwhile (hub 1f09478a §2.2,
// §6.3 8).
func pinnedSelfHeal(pool *daosv1alpha1.DaosPool) (string, bool) {
	if pool.Spec.Profile == daosv1alpha1.PoolProfileKVCache && kvcacheRedundancy(pool) == "none" {
		return "none", true
	}
	return "", false
}

// reintegrationMode is the reintegration property a pool is created with. Without
// redundancy, DAOS's default (data_sync) discards the returning targets' data and rebuilds
// it from replicas that do not exist: a node reboot followed by the documented `rank
// reintegrate` would lose everything that was on it. incremental keeps that data. An
// explicit spec.properties.reintegration wins.
func reintegrationMode(pool *daosv1alpha1.DaosPool) string {
	if m, pinned := pinnedReintegration(pool); pinned {
		return m
	}
	return "data_sync"
}

// pinnedReintegration is the reintegration mode the operator keeps a pool on: an
// explicit spec.properties.reintegration, or incremental for a pool without
// redundancy. A redundant pool without the property is left on whatever DAOS has.
func pinnedReintegration(pool *daosv1alpha1.DaosPool) (string, bool) {
	if m, set := pool.Spec.Properties["reintegration"]; set {
		return m, true
	}
	if redundancyFactor(pool) == 0 {
		return "incremental", true
	}
	return "", false
}

// queriedProp reads one property from the query Job's second command
// (`pool get-prop <pool> reintegration,self_heal`); ok is false when it did not answer.
func queriedProp(out, name string) (string, bool) {
	envs, err := dmg.ParseAll(out)
	if err != nil || len(envs) < 2 {
		return "", false
	}
	props := envs[1]
	if fallbackAnswer(out) != nil {
		props = envs[2]
	}
	if props.Error != nil {
		return "", false
	}
	mode, found, err := dmg.PoolProp(props, name)
	if err != nil || !found || mode == "" {
		return "", false
	}
	return mode, true
}

// opCommand is how an operation reads in conditions and events.
func opCommand(op string) string {
	if op == opReintMode {
		return "set-prop reintegration"
	}
	if op == opSelfHeal {
		return "set-prop self_heal"
	}
	return op
}

// fallbackAnswer is the health-only pool query the Job ran after the full one timed out:
// the envelope after the timeout envelope, when the get-prop answer follows it too.
func fallbackAnswer(out string) *dmg.Envelope {
	envs, err := dmg.ParseAll(out)
	if err != nil || len(envs) != 3 || envs[0].Error == nil || dmg.Classify(*envs[0].Error) != dmg.ErrTimeout {
		return nil
	}
	return envs[1]
}

func parseResult(res *dmg.Result) (*dmg.Envelope, error) {
	if res.Failure != "" && res.Output == "" {
		return nil, fmt.Errorf("job failed: %s", res.Failure)
	}
	return dmg.Parse(res.Output)
}

// startOp records the operation and creates its Job.
func (r *DaosPoolReconciler) startOp(ctx context.Context, pool *daosv1alpha1.DaosPool, sys *daosv1alpha1.DaosSystem, ns string, status daosv1alpha1.DaosPoolStatus, op string) (ctrl.Result, error) {
	if pool.Spec.External { // every caller checks this first; the last line of defence
		return ctrl.Result{}, fmt.Errorf("refused dmg pool %s on external pool %s", opCommand(op), poolLabel(pool))
	}
	if _, err := r.Dmg.Run(ctx, r.opSpec(pool, sys, ns, op)); err != nil {
		return ctrl.Result{}, fmt.Errorf("start %s: %w", op, err)
	}
	status.Operation = op
	meta.SetStatusCondition(&status.Conditions, metav1.Condition{Type: daosv1alpha1.ConditionReady, Status: metav1.ConditionFalse,
		Reason: strings.ToUpper(op[:1]) + op[1:] + "InProgress", Message: "dmg pool " + opCommand(op) + " is running", ObservedGeneration: pool.Generation})
	r.event(pool, corev1.EventTypeNormal, "Pool"+strings.ToUpper(op[:1])+op[1:], "dmg pool "+opCommand(op)+" started")
	return r.updateStatus(ctx, pool, status, poolRequeueOp)
}

// pollOp waits for the in-flight Job and applies its result.
func (r *DaosPoolReconciler) pollOp(ctx context.Context, pool *daosv1alpha1.DaosPool, sys *daosv1alpha1.DaosSystem, ns string, status daosv1alpha1.DaosPoolStatus) (ctrl.Result, error) {
	op := status.Operation
	res, err := r.Dmg.Run(ctx, r.opSpec(pool, sys, ns, op))
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("poll %s: %w", op, err)
	}
	if !res.Done {
		return ctrl.Result{RequeueAfter: poolRequeueOp}, nil
	}
	status.Operation = ""
	status.ObservedGeneration = pool.Generation
	env, perr := parseResult(res)
	failed := func(msg string) (ctrl.Result, error) {
		reason := strings.ToUpper(op[:1]) + op[1:] + "Failed"
		meta.SetStatusCondition(&status.Conditions, metav1.Condition{Type: daosv1alpha1.ConditionReady, Status: metav1.ConditionFalse, Reason: reason, Message: msg, ObservedGeneration: pool.Generation})
		r.event(pool, corev1.EventTypeWarning, reason, msg)
		return r.updateStatus(ctx, pool, status, poolRequeueFailed)
	}
	if perr != nil {
		return failed("dmg pool " + opCommand(op) + ": " + perr.Error())
	}
	if env.Error != nil {
		if op == opCreate {
			return failed("dmg pool " + opCommand(op) + ": " + *env.Error + poolCreateHint(pool, *env.Error))
		}
		return failed("dmg pool " + opCommand(op) + ": " + *env.Error)
	}
	switch op {
	case opCreate:
		uuid, ranks, err := dmg.PoolCreate(env)
		if err != nil {
			return failed(err.Error())
		}
		status.UUID, status.Label, status.EnabledRanks = uuid, poolLabel(pool), ranks
		status.ReintegrationMode = reintegrationMode(pool)
		status.AppliedACLHash = aclHash(pool.Spec.ACL) // create wrote the ACL file
		r.event(pool, corev1.EventTypeNormal, "PoolCreated", "pool "+poolLabel(pool)+" created, uuid "+uuid)
	case opACL:
		status.AppliedACLHash = aclHash(pool.Spec.ACL)
		r.event(pool, corev1.EventTypeNormal, "PoolACLApplied", "ACL overwritten from spec.acl")
	case opExtend:
		r.event(pool, corev1.EventTypeNormal, "PoolExtended", "pool extended to ranks "+ranksCSV(pool.Spec.Ranks))
	case opReintMode:
		want, _ := pinnedReintegration(pool)
		status.ReintegrationMode = want
		r.event(pool, corev1.EventTypeNormal, "ReintegrationModeRestored", "pool "+poolLabel(pool)+" set back to reintegration:"+want)
	case opSelfHeal:
		want, _ := pinnedSelfHeal(pool)
		status.SelfHeal = want
		r.event(pool, corev1.EventTypeNormal, "SelfHealPinned", "pool "+poolLabel(pool)+" set to self_heal:"+want+" (profile kvcache)")
	}
	meta.SetStatusCondition(&status.Conditions, metav1.Condition{Type: daosv1alpha1.ConditionReady, Status: metav1.ConditionUnknown, Reason: "Querying", Message: "dmg pool " + opCommand(op) + " succeeded; refreshing", ObservedGeneration: pool.Generation})
	clearHold(poolKey(pool))
	return r.updateStatus(ctx, pool, status, time.Second)
}

// finalize decides what deletion of the DaosPool means for the DAOS pool.
func (r *DaosPoolReconciler) finalize(ctx context.Context, pool *daosv1alpha1.DaosPool, sys *daosv1alpha1.DaosSystem, ns string, status daosv1alpha1.DaosPoolStatus) (ctrl.Result, error) {
	forgetPool(pool.Name) // not probed any more
	if !controllerutil.ContainsFinalizer(pool, daosv1alpha1.FinalizerPool) {
		return ctrl.Result{}, nil
	}
	approved := pool.Annotations[daosv1alpha1.AnnotationDestroyApproved] == "true"
	if pool.Spec.External {
		// the DAOS pool belongs to whoever manages it: only the DaosPool goes
		if approved {
			r.event(pool, corev1.EventTypeWarning, "DestroyRefused", fmt.Sprintf("DaosPool is spec.external: the operator never destroys the DAOS pool, "+
				"%s=true is ignored. Pool %s (uuid %s) is kept; destroy it where it is managed", daosv1alpha1.AnnotationDestroyApproved, poolLabel(pool), status.UUID))
		} else {
			r.event(pool, corev1.EventTypeNormal, "PoolReleased", fmt.Sprintf("DaosPool deleted; external pool %s (uuid %s) is kept", poolLabel(pool), status.UUID))
		}
		controllerutil.RemoveFinalizer(pool, daosv1alpha1.FinalizerPool)
		return ctrl.Result{}, r.Update(ctx, pool)
	}
	if !approved || status.UUID == "" {
		if status.UUID != "" {
			r.event(pool, corev1.EventTypeWarning, "PoolOrphaned", fmt.Sprintf("DaosPool deleted without %s=true: DAOS pool %s (uuid %s) is kept; remove it by hand with `dmg pool destroy %s` if that is intended",
				daosv1alpha1.AnnotationDestroyApproved, poolLabel(pool), status.UUID, poolLabel(pool)))
		}
		controllerutil.RemoveFinalizer(pool, daosv1alpha1.FinalizerPool)
		return ctrl.Result{}, r.Update(ctx, pool)
	}
	res, err := r.Dmg.Run(ctx, r.opSpec(pool, sys, ns, opDestroy))
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("destroy job: %w", err)
	}
	if !res.Done {
		if status.Operation != opDestroy {
			status.Operation = opDestroy
			if status.DestroyAttempts < destroyStallAfter { // a slow retry keeps DestroyStalled visible
				meta.SetStatusCondition(&status.Conditions, metav1.Condition{Type: daosv1alpha1.ConditionReady, Status: metav1.ConditionFalse, Reason: "Destroying", Message: "dmg pool destroy is running", ObservedGeneration: pool.Generation})
			}
			return r.updateStatus(ctx, pool, status, poolRequeueOp)
		}
		return ctrl.Result{RequeueAfter: poolRequeueOp}, nil
	}
	env, perr := parseResult(res)
	if perr == nil && env.Error != nil && dmg.Classify(*env.Error) != dmg.ErrNotFound {
		perr = fmt.Errorf("%s", *env.Error)
	}
	if perr != nil {
		status.Operation = ""
		status.DestroyAttempts++
		n := status.DestroyAttempts
		if n >= destroyStallAfter {
			msg := fmt.Sprintf("dmg pool destroy failed %d attempts in a row, last: %v. A rank holding the pool is probably down "+
				"(kubectl daos system status). The operator now retries every %s: bring the rank back, or remove the %s "+
				"annotation to release the DaosPool and keep the DAOS pool (uuid %s)",
				n, perr, destroyStalledRetry, daosv1alpha1.AnnotationDestroyApproved, status.UUID)
			meta.SetStatusCondition(&status.Conditions, metav1.Condition{Type: daosv1alpha1.ConditionReady, Status: metav1.ConditionFalse, Reason: "DestroyStalled", Message: msg, ObservedGeneration: pool.Generation})
			if n == destroyStallAfter { // once, not on every slow retry
				r.event(pool, corev1.EventTypeWarning, "DestroyStalled", msg)
			}
			return r.updateStatus(ctx, pool, status, destroyStalledRetry)
		}
		msg := fmt.Sprintf("dmg pool destroy (attempt %d/%d): %v; retrying. The DaosPool stays until destroy succeeds or the annotation is removed (then the pool is kept)",
			n, destroyStallAfter, perr)
		meta.SetStatusCondition(&status.Conditions, metav1.Condition{Type: daosv1alpha1.ConditionReady, Status: metav1.ConditionFalse, Reason: "DestroyFailed", Message: msg, ObservedGeneration: pool.Generation})
		r.event(pool, corev1.EventTypeWarning, "DestroyFailed", msg)
		return r.updateStatus(ctx, pool, status, poolRequeueIdle)
	}
	r.event(pool, corev1.EventTypeNormal, "PoolDestroyed", "DAOS pool "+poolLabel(pool)+" destroyed on request")
	controllerutil.RemoveFinalizer(pool, daosv1alpha1.FinalizerPool)
	return ctrl.Result{}, r.Update(ctx, pool)
}

func (r *DaosPoolReconciler) updateStatus(ctx context.Context, pool *daosv1alpha1.DaosPool, st daosv1alpha1.DaosPoolStatus, requeue time.Duration) (ctrl.Result, error) {
	r.noteUnanswered(pool, &st)
	err := retry.RetryOnConflict(retry.DefaultBackoff, func() error {
		latest := &daosv1alpha1.DaosPool{}
		if err := r.Get(ctx, types.NamespacedName{Name: pool.Name}, latest); err != nil {
			return err
		}
		latest.Status = st
		return r.Status().Update(ctx, latest)
	})
	if err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if requeue > 0 {
		return ctrl.Result{RequeueAfter: requeue}, nil
	}
	return ctrl.Result{}, nil
}

// noteUnanswered exports how long DAOS has not answered the pool's query and warns about it
// past outageWarnAfter, again every outageWarnEvery (outage.go).
func (r *DaosPoolReconciler) noteUnanswered(pool *daosv1alpha1.DaosPool, st *daosv1alpha1.DaosPoolStatus) {
	if !pool.DeletionTimestamp.IsZero() {
		forgetPool(pool.Name)
		return
	}
	reason, msg, _, down := poolUnanswered(st)
	// the hint for a first look after an operator restart comes from the status stored before
	// this reconcile, and only when it already said DAOS did not answer: an Unknown that was
	// Querying until now keeps its time when it turns ProbeFailed
	var hint time.Time
	if _, _, storedSince, stored := poolUnanswered(&pool.Status); stored {
		hint = storedSince
	}
	now := time.Now()
	since, warn := outageCheck("pool/"+pool.Name, now, down, hint)
	if !down {
		poolUnansweredSeconds.WithLabelValues(pool.Name).Set(0)
		return
	}
	poolUnansweredSeconds.WithLabelValues(pool.Name).Set(now.Sub(since).Seconds())
	if warn {
		r.event(pool, corev1.EventTypeWarning, "PoolUnanswered", fmt.Sprintf("DAOS has not answered the query of pool %s for %s (%s: %s). "+
			"I/O on it is likely stuck too: check the system's ranks (kubectl get daossystem) and whether the pool service "+
			"has a quorum (its replicas are in dmg pool query's svc_ranks)", poolLabel(pool), now.Sub(since).Round(time.Minute), reason, msg))
	}
}

// SetupWithManager sets up the controller with the Manager.
func (r *DaosPoolReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(&daosv1alpha1.DaosPool{}).
		Owns(&batchv1.Job{}).
		Named("daospool").
		Complete(r)
}

// poolCreateHint adds what usually fixes a DER_NOSPACE create on an MD-on-SSD system: at the
// default mem-ratio of 100 every rank's metadata must fit its RAM memory file, which capped a
// 2 TiB pool on a 16 GiB ram tier (moon, 2026-11-13; da1~3, 2026-09-28).
func poolCreateHint(pool *daosv1alpha1.DaosPool, errMsg string) string {
	if pool.Spec.MemRatioPercent != nil || !strings.Contains(errMsg, "DER_NOSPACE") {
		return ""
	}
	return "; on an MD-on-SSD system each rank's metadata must fit its RAM tier at the default mem-ratio 100: " +
		"set spec.memRatioPercent (e.g. 10) or ask for a smaller pool"
}
