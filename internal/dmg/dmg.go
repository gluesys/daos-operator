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

// Package dmg runs the DAOS admin tool as a Kubernetes Job (exastor/daos-images
// daos-admin image) and parses its JSON output. The operator never links DAOS
// libraries: everything it knows about the management service comes from
// `dmg -j`, so status is always what dmg said, never a second source of truth.
package dmg

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"k8s.io/apimachinery/pkg/api/resource"
	"sort"
	"strings"
	"sync"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
)

// RunSpec describes one dmg invocation.
type RunSpec struct {
	// Owner becomes the Job's controller reference (GC + watch).
	Owner client.Object
	// Namespace and Name of the Job. The name is deterministic per purpose
	// ("<sys>-dmg-query"); a finished Job is deleted after its output is read.
	Namespace, Name string
	Image           string
	// ControlConfigMap holds daos_control.yml (key daos_control.yml).
	ControlConfigMap string
	// Args follow `dmg -j`; the admin entrypoint adds `-o /etc/daos/daos_control.yml`.
	Args []string
	// Then is a second dmg command run in the same pod, right after Args. One pod
	// answers two questions and the output carries both envelopes (see ParseAll).
	// It bypasses the admin entrypoint, so dmg reads its default config path --
	// which is the path the control ConfigMap is mounted at anyway.
	Then []string
	// FirstTimeoutSeconds bounds Args when Then is set: past it the pod prints an
	// envelope whose error is TimeoutError and goes on to Then. dmg's own request
	// deadline is a fixed 5 min, and `dmg system query` waits that long while the
	// management service is stuck on a dead rank -- with Then never reached and
	// the Job running to its deadline with no output at all (lane A, 2026-10-21).
	FirstTimeoutSeconds int
	// Fallback runs only when Args ran past FirstTimeoutSeconds, right after the
	// timeout envelope and before Then: a cheaper form of the same question.
	Fallback []string
	// Command replaces the default `dmg -j <Args>` entirely (e.g. a bash -c wrapper
	// that writes an ACL file first, or a `daos` client invocation).
	Command          []string
	Env              []corev1.EnvVar
	NodeSelector     map[string]string
	Tolerations      []corev1.Toleration
	ImagePullSecrets []corev1.LocalObjectReference
	Labels           map[string]string
	// DeadlineSeconds bounds the Job (default 600).
	DeadlineSeconds int64
	// Sidecar runs next to the main container as a native sidecar (initContainer
	// with restartPolicy Always, Kubernetes >= 1.29) -- used for daos_agent, which
	// the `daos` client needs. The Job still completes when the main container exits.
	Sidecar *corev1.Container
	// Volumes and Mounts are added to the pod / main container (control config is always mounted).
	Volumes []corev1.Volume
	Mounts  []corev1.VolumeMount
	// CertsSecret, when set, is mounted at /etc/daos/certs: CertsFiles (path -> key)
	// into the main container and SidecarCertsFiles into the sidecar.
	CertsSecret       string
	CertsFiles        map[string]string
	SidecarCertsFiles map[string]string
	// Privileged runs the main container privileged (RDMA device access for the client library).
	Privileged bool
	// ShareProcessNamespace lets the agent sidecar validate the client process.
	ShareProcessNamespace bool
	// Identity, when set, is recorded on the Job (AnnotationIdentity). A Job of the
	// same name recorded with another Identity, or with none, is deleted unread and
	// Run reports Done=false, so an answer to an earlier form of the question is
	// never returned. Without Identity a Job is read whatever it records.
	Identity string
}

// AnnotationIdentity records RunSpec.Identity on the Job.
const AnnotationIdentity = "daos.gluesys.com/dmg-identity"

// Result is what came back. Done=false means the Job is still running (or was
// just created); poll again.
type Result struct {
	Done bool
	// ExitCode of the dmg container; -1 when the pod never ran.
	ExitCode int32
	// Output is the combined stdout/stderr of the container (dmg -j writes JSON to stdout).
	Output string
	// Failure describes a Job-level failure (deadline, unschedulable) when Output is empty.
	Failure string
	// Started is when the dmg container started, i.e. when the answer was taken; zero when unknown.
	// The result is read on a later reconcile -- after an operator restart, minutes later -- so
	// "now" at read time is not when the system looked like this.
	Started time.Time
}

// QueriedAt is when the result describes the system: Started when known, else fallback.
func (r *Result) QueriedAt(fallback time.Time) time.Time {
	if r == nil || r.Started.IsZero() {
		return fallback
	}
	return r.Started
}

// Runner runs dmg. The controller depends on this interface so tests can script outputs.
type Runner interface {
	Run(ctx context.Context, spec RunSpec) (*Result, error)
}

// JobRunner is the real Runner: one Kubernetes Job per invocation.
type JobRunner struct {
	Client client.Client
	Kube   kubernetes.Interface
	Scheme *runtime.Scheme

	// Now is the clock (tests); nil means time.Now.
	Now func() time.Time

	mu       sync.Mutex
	consumed map[types.NamespacedName]consumedJob
}

// consumedJob is a Job whose result Run already returned and deleted.
type consumedJob struct {
	uid types.UID
	at  time.Time
}

// consumedGrace is how long after Run returned a Job's result it will not create a Job
// of the same name again. A controller that just consumed a result writes it to the owner's
// status, but its next reconcile can still read the owner from a cache that predates that
// write (an operation still in flight) together with a Job cache that already lost the
// Job. Run would then start the same command again: lane A, 2026-11-17, `dmg pool create`
// and `daos cont create` ran a second time a second after the first finished and left
// Failed Jobs ("already exists"). The cache catches up within this window; a caller that
// still wants the Job after it gets it created then.
const consumedGrace = 15 * time.Second

func (j *JobRunner) now() time.Time {
	if j.Now != nil {
		return j.Now()
	}
	return time.Now()
}

// recentlyConsumed reports whether a Job of this name had its result returned within
// consumedGrace (uid empty), or is that very Job (uid set: still in the cache, being deleted).
func (j *JobRunner) recentlyConsumed(key types.NamespacedName, uid types.UID) bool {
	j.mu.Lock()
	defer j.mu.Unlock()
	c, ok := j.consumed[key]
	if !ok {
		return false
	}
	if uid != "" {
		return c.uid == uid
	}
	if j.now().Sub(c.at) < consumedGrace {
		return true
	}
	delete(j.consumed, key)
	return false
}

func (j *JobRunner) markConsumed(key types.NamespacedName, uid types.UID) {
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.consumed == nil {
		j.consumed = map[types.NamespacedName]consumedJob{}
	}
	j.consumed[key] = consumedJob{uid: uid, at: j.now()}
}

const container = "dmg"

// Run creates the Job when absent, reports Done=false while it runs, and once it
// finished returns its output and deletes it so the next Run starts fresh -- but not
// within consumedGrace of returning a result: until then it reports Done=false and
// creates nothing.
func (j *JobRunner) Run(ctx context.Context, s RunSpec) (*Result, error) {
	key := types.NamespacedName{Namespace: s.Namespace, Name: s.Name}
	job := &batchv1.Job{}
	err := j.Client.Get(ctx, key, job)
	if apierrors.IsNotFound(err) {
		if j.recentlyConsumed(key, "") {
			return &Result{}, nil // a reconcile from a stale cache: do not run the command again
		}
		return &Result{}, j.create(ctx, s)
	}
	if err != nil {
		return nil, err
	}
	if !job.DeletionTimestamp.IsZero() || j.recentlyConsumed(key, job.UID) {
		return &Result{}, nil // previous run still being removed
	}
	if s.Identity != "" && job.Annotations[AnnotationIdentity] != s.Identity {
		// a Job of this name asking another question (a pool query of a label since
		// changed), or one that cannot say which (no annotation: made by an older
		// operator): its answer is not known to be for this caller. Remove it unread;
		// the next Run starts the right one. Costs one extra query after an upgrade
		if err := j.Client.Delete(ctx, job, client.PropagationPolicy(metav1.DeletePropagationBackground)); err != nil && !apierrors.IsNotFound(err) {
			return nil, err
		}
		return &Result{}, nil
	}
	finished, failure := jobFinished(job)
	if !finished {
		return &Result{}, nil
	}
	res := &Result{Done: true, ExitCode: -1, Failure: failure}
	pods := &corev1.PodList{}
	if err := j.Client.List(ctx, pods, client.InNamespace(s.Namespace), client.MatchingLabels{"job-name": s.Name}); err != nil {
		return nil, err
	}
	if len(pods.Items) > 0 {
		sort.Slice(pods.Items, func(a, b int) bool {
			return pods.Items[a].CreationTimestamp.After(pods.Items[b].CreationTimestamp.Time)
		})
		p := pods.Items[0]
		for _, cs := range p.Status.ContainerStatuses {
			if cs.Name == container && cs.State.Terminated != nil {
				res.ExitCode = cs.State.Terminated.ExitCode
				res.Started = cs.State.Terminated.StartedAt.Time
			}
		}
		if j.Kube != nil {
			rc, err := j.Kube.CoreV1().Pods(s.Namespace).GetLogs(p.Name, &corev1.PodLogOptions{Container: container}).Stream(ctx)
			if err != nil {
				return nil, fmt.Errorf("logs of %s: %w", p.Name, err)
			}
			b, err := io.ReadAll(rc)
			_ = rc.Close()
			if err != nil {
				return nil, err
			}
			res.Output = string(b)
		}
	}
	// remove the Job (and its pod) so a later Run can create a new one
	if err := j.Client.Delete(ctx, job, client.PropagationPolicy(metav1.DeletePropagationBackground)); err != nil && !apierrors.IsNotFound(err) {
		return nil, err
	}
	j.markConsumed(key, job.UID)
	return res, nil
}

func jobFinished(job *batchv1.Job) (bool, string) {
	for _, c := range job.Status.Conditions {
		if c.Status != corev1.ConditionTrue {
			continue
		}
		switch c.Type {
		case batchv1.JobComplete:
			return true, ""
		case batchv1.JobFailed:
			return true, strings.TrimSpace(c.Reason + ": " + c.Message)
		}
	}
	return false, ""
}

func (j *JobRunner) create(ctx context.Context, s RunSpec) error {
	deadline := s.DeadlineSeconds
	if deadline <= 0 {
		deadline = 600
	}
	labels := map[string]string{"app.kubernetes.io/name": "daos-dmg", "app.kubernetes.io/managed-by": "daos-operator"}
	for k, v := range s.Labels {
		labels[k] = v
	}
	command := s.Command
	if len(command) == 0 {
		// admin entrypoint: "dmg ..." -> exec dmg -o /etc/daos/daos_control.yml ...
		command = append([]string{"dmg", "-j"}, s.Args...)
		if len(s.Then) > 0 {
			first := dmgLine(s.Args)
			if s.FirstTimeoutSeconds > 0 {
				// only timeout's own exit code: dmg exits 1 after printing an error envelope,
				// and a second envelope would shift Then's answer to the wrong place
				onTimeout := "echo " + ShellQuote(timeoutEnvelope(s.FirstTimeoutSeconds))
				if len(s.Fallback) > 0 {
					onTimeout += "; " + dmgLine(s.Fallback)
				}
				first = fmt.Sprintf("timeout %d %s; if [ $? -eq 124 ]; then %s; fi", s.FirstTimeoutSeconds, first, onTimeout)
			}
			command = []string{"sh", "-c", first + "; " + dmgLine(s.Then)}
		}
	}
	volumes := append([]corev1.Volume{{Name: "control", VolumeSource: corev1.VolumeSource{ConfigMap: &corev1.ConfigMapVolumeSource{
		LocalObjectReference: corev1.LocalObjectReference{Name: s.ControlConfigMap}}}}}, s.Volumes...)
	mounts := append([]corev1.VolumeMount{{Name: "control", MountPath: "/etc/daos/daos_control.yml", SubPath: "daos_control.yml", ReadOnly: true}}, s.Mounts...)
	var sec *corev1.SecurityContext
	if s.Privileged {
		sec = &corev1.SecurityContext{Privileged: ptr.To(true)}
	}
	if s.CertsSecret != "" {
		volumes = append(volumes, secretVolume("certs", s.CertsSecret, s.CertsFiles))
		mounts = append(mounts, corev1.VolumeMount{Name: "certs", MountPath: "/etc/daos/certs", ReadOnly: true})
	}
	var inits []corev1.Container
	if s.Sidecar != nil {
		sc := *s.Sidecar
		sc.RestartPolicy = ptr.To(corev1.ContainerRestartPolicyAlways)
		if s.CertsSecret != "" && len(s.SidecarCertsFiles) > 0 {
			volumes = append(volumes, secretVolume("sidecar-certs", s.CertsSecret, s.SidecarCertsFiles))
			sc.VolumeMounts = append(sc.VolumeMounts, corev1.VolumeMount{Name: "sidecar-certs", MountPath: "/etc/daos/certs", ReadOnly: true})
		}
		withDefaultRequests(&sc.Resources)
		inits = append(inits, sc)
	}
	var mainRes corev1.ResourceRequirements
	withDefaultRequests(&mainRes)
	var shareNS *bool
	if s.ShareProcessNamespace {
		shareNS = ptr.To(true)
	}
	job := &batchv1.Job{ObjectMeta: metav1.ObjectMeta{Namespace: s.Namespace, Name: s.Name, Labels: labels}}
	if s.Identity != "" {
		job.Annotations = map[string]string{AnnotationIdentity: s.Identity}
	}
	job.Spec = batchv1.JobSpec{
		BackoffLimit:            ptr.To(int32(0)),
		ActiveDeadlineSeconds:   ptr.To(deadline),
		TTLSecondsAfterFinished: ptr.To(int32(3600)), // safety net if the operator is down
		Template: corev1.PodTemplateSpec{
			ObjectMeta: metav1.ObjectMeta{Labels: labels},
			Spec: corev1.PodSpec{
				RestartPolicy: corev1.RestartPolicyNever,
				// same network as the servers: hostlist addresses are node IPs
				HostNetwork:           true,
				DNSPolicy:             corev1.DNSClusterFirstWithHostNet,
				ShareProcessNamespace: shareNS,
				NodeSelector:          s.NodeSelector,
				Tolerations:           s.Tolerations,
				ImagePullSecrets:      s.ImagePullSecrets,
				Volumes:               volumes,
				InitContainers:        inits,
				Containers: []corev1.Container{{
					Name:            container,
					Image:           s.Image,
					ImagePullPolicy: corev1.PullIfNotPresent,
					Command:         command,
					Env:             s.Env,
					SecurityContext: sec,
					VolumeMounts:    mounts,
					Resources:       mainRes,
				}},
			},
		},
	}
	if s.Owner != nil && j.Scheme != nil {
		if err := controllerutil.SetControllerReference(s.Owner, job, j.Scheme); err != nil {
			return err
		}
	}
	err := j.Client.Create(ctx, job)
	if apierrors.IsAlreadyExists(err) {
		return nil
	}
	return err
}

// secretVolume projects selected Secret keys (path -> key); *.key files are 0400.
// Job pods run on the storage nodes next to an engine that busy-polls its cores. Without a CPU
// request a pod is BestEffort, gets the minimum CPU share, and every daos/dmg call took 8-80 s
// instead of <0.5 s (CI cluster, 2026-10-03): a PVC took 5-7 minutes, and an agent that missed
// the client's socket wait failed creates with DER_AGENT_COMM. Requests set by the caller win.
var defaultJobRequests = corev1.ResourceList{
	corev1.ResourceCPU:    resource.MustParse("250m"),
	corev1.ResourceMemory: resource.MustParse("64Mi"),
}

func withDefaultRequests(r *corev1.ResourceRequirements) {
	if r.Requests == nil {
		r.Requests = corev1.ResourceList{}
	}
	for k, v := range defaultJobRequests {
		if _, ok := r.Requests[k]; !ok {
			r.Requests[k] = v.DeepCopy()
		}
	}
}

func secretVolume(name, secret string, files map[string]string) corev1.Volume {
	items := make([]corev1.KeyToPath, 0, len(files))
	for path, key := range files {
		mode := int32(0o444)
		if strings.HasSuffix(key, ".key") {
			mode = 0o400
		}
		items = append(items, corev1.KeyToPath{Key: key, Path: path, Mode: ptr.To(mode)})
	}
	sort.Slice(items, func(i, j int) bool { return items[i].Path < items[j].Path })
	return corev1.Volume{Name: name, VolumeSource: corev1.VolumeSource{Secret: &corev1.SecretVolumeSource{SecretName: secret, Items: items, DefaultMode: ptr.To(int32(0o444))}}}
}

// Envelope is the `dmg -j` output frame.
type Envelope struct {
	Response json.RawMessage `json:"response"`
	Error    *string         `json:"error"`
	Status   int             `json:"status"`
}

// Parse extracts the JSON envelope from dmg/daos output. Pod logs merge stdout
// and stderr, so client-library log lines may precede the JSON and the tool's
// own "ERROR: dmg: ..." line may follow it; only the first envelope counts. A
// log line may itself carry a brace (or a JSON object of its own), so each
// brace is tried in turn and only an object with a "status" key is taken.
func Parse(out string) (*Envelope, error) {
	e, _, err := nextEnvelope(out)
	if err != nil {
		return nil, err
	}
	if e == nil {
		return nil, fmt.Errorf("no JSON in dmg output: %q", strings.TrimSpace(firstLine(out)))
	}
	return e, nil
}

// nextEnvelope finds the first envelope in s and returns it with the rest of s
// after it, or nil when there is none. A brace that starts no envelope is skipped;
// err is the decode error of the first one that looked like JSON but was not, for
// output that holds no envelope at all.
func nextEnvelope(s string) (*Envelope, string, error) {
	var firstErr error
	for rest := s; ; {
		i := strings.Index(rest, "{")
		if i < 0 {
			if firstErr != nil {
				return nil, "", fmt.Errorf("dmg output is not JSON: %w", firstErr)
			}
			return nil, "", nil
		}
		dec := json.NewDecoder(strings.NewReader(rest[i:]))
		var raw map[string]json.RawMessage
		if err := dec.Decode(&raw); err != nil {
			if firstErr == nil {
				firstErr = err
			}
			rest = rest[i+1:]
			continue
		}
		end := i + int(dec.InputOffset())
		if _, ok := raw["status"]; !ok {
			// a JSON object of some other kind (a structured log line): skip all of it,
			// so an object nested inside (`"detail":{"status":0}`) is not taken either
			rest = rest[end:]
			continue
		}
		var e Envelope
		if err := json.Unmarshal([]byte(rest[i:end]), &e); err != nil {
			rest = rest[end:]
			continue
		}
		return &e, rest[end:], nil
	}
}

// dmgLine renders one `dmg -j ...` shell command.
// TimeoutError starts the error of the envelope a pod prints when the first of
// its two commands ran past RunSpec.FirstTimeoutSeconds (Classify: ErrTimeout).
const TimeoutError = "dmg: no answer within"

func timeoutEnvelope(secs int) string {
	return fmt.Sprintf(`{"response":null,"error":"%s %d s","status":-1}`, TimeoutError, secs)
}

func dmgLine(args []string) string {
	out := "dmg -j"
	for _, a := range args {
		out += " " + ShellQuote(a)
	}
	return out
}

// ParseAll extracts every JSON envelope from the output, in order. A pod running
// two dmg commands (RunSpec.Then) prints two, and either may be followed on the
// merged stream by the tool's own "ERROR: dmg: ..." lines -- so this skips what
// does not decode instead of stopping at the first one.
func ParseAll(out string) ([]*Envelope, error) {
	var envs []*Envelope
	for rest := out; ; {
		e, after, err := nextEnvelope(rest)
		if e == nil {
			if len(envs) == 0 && err != nil {
				return nil, err
			}
			break
		}
		envs = append(envs, e)
		rest = after
	}
	if len(envs) == 0 {
		return nil, fmt.Errorf("no JSON in dmg output: %q", strings.TrimSpace(firstLine(out)))
	}
	return envs, nil
}

// LeaderInfo is the response of `dmg -j system leader-query`.
type LeaderInfo struct {
	CurrentLeader string   `json:"current_leader"`
	Replicas      []string `json:"replicas"`
	DownReplicas  []string `json:"down_replicas"`
}

// LeaderQuery parses `dmg -j system leader-query`. An empty CurrentLeader means
// the management service has no quorum: it still answers reads from a replica's
// local copy, but elects nobody and accepts no writes.
func LeaderQuery(e *Envelope) (*LeaderInfo, error) {
	if len(e.Response) == 0 || string(e.Response) == "null" {
		return nil, nil
	}
	var info LeaderInfo
	if err := json.Unmarshal(e.Response, &info); err != nil {
		return nil, fmt.Errorf("leader query response: %w", err)
	}
	return &info, nil
}

func firstLine(s string) string {
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		return s[:i]
	}
	return s
}

// ErrorKind classifies a dmg error string.
type ErrorKind int

const (
	// ErrNone: no error.
	ErrNone ErrorKind = iota
	// ErrUnformatted: the management service exists but was never formatted
	// (system.ErrUninitialized / ErrRaftUnavail in the DAOS control plane).
	ErrUnformatted
	// ErrUnreachable: no management-service replica answered.
	ErrUnreachable
	// ErrNotFound: the pool or container does not exist.
	ErrNotFound
	// ErrOther: anything else; the message is shown as is.
	ErrOther
	// ErrTimeout: the command ran past RunSpec.FirstTimeoutSeconds.
	ErrTimeout
)

// Classify maps a dmg error message to an ErrorKind.
func Classify(msg string) ErrorKind {
	m := strings.ToLower(msg)
	switch {
	case m == "":
		return ErrNone
	case strings.HasPrefix(msg, TimeoutError):
		return ErrTimeout
	case strings.Contains(m, "system is uninitialized"), strings.Contains(m, "storage format required"),
		strings.Contains(m, "raft service unavailable"):
		return ErrUnformatted
	case strings.Contains(m, "unable to find pool service with label"), strings.Contains(m, "der_nonexist"),
		strings.Contains(m, "does not exist"), strings.Contains(m, "not found"):
		return ErrNotFound
	case strings.Contains(m, "unable to contact the daos management service"), strings.Contains(m, "connection refused"),
		strings.Contains(m, "no route to host"), strings.Contains(m, "deadline exceeded"), strings.Contains(m, "i/o timeout"),
		strings.Contains(m, "der_unreach"), strings.Contains(m, "unreachable node"), strings.Contains(m, "refused the connection"):
		return ErrUnreachable
	default:
		return ErrOther
	}
}

// RFExceeded reports a container that DAOS refuses to open because more of its fault
// domains failed than its redundancy factor allows (DER_RF, health UNCLEAN). The JSON
// error only says "errno 5 (Input/output error)"; the client's ERR log line on stderr,
// which is part of the Job output, names DER_RF.
func RFExceeded(output string) bool {
	m := strings.ToLower(output)
	return strings.Contains(m, "der_rf(") || strings.Contains(m, "failures exceed rf")
}

// Member is one row of `dmg -j system query -v`.
type Member struct {
	Rank        int32  `json:"rank"`
	Addr        string `json:"addr"`
	State       string `json:"state"`
	FaultDomain string `json:"fault_domain"`
	UUID        string `json:"uuid"`
	Info        string `json:"info"`
}

// SystemQuery parses the response of `dmg -j system query -v`.
func SystemQuery(e *Envelope) ([]Member, error) {
	var resp struct {
		Members []Member `json:"members"`
	}
	if len(e.Response) == 0 || string(e.Response) == "null" {
		return nil, nil
	}
	if err := json.Unmarshal(e.Response, &resp); err != nil {
		return nil, fmt.Errorf("system query response: %w", err)
	}
	sort.Slice(resp.Members, func(i, j int) bool { return resp.Members[i].Rank < resp.Members[j].Rank })
	return resp.Members, nil
}

// StorageFormat parses `dmg -j storage format`: per-host errors keyed by message.
func StorageFormat(e *Envelope) (hostErrors map[string]string, err error) {
	var resp struct {
		HostErrors map[string]string `json:"host_errors"`
	}
	if len(e.Response) == 0 || string(e.Response) == "null" {
		return nil, nil
	}
	if err := json.Unmarshal(e.Response, &resp); err != nil {
		return nil, fmt.Errorf("storage format response: %w", err)
	}
	return resp.HostErrors, nil
}

// Host strips the port from a member address ("10.0.0.1:10001" -> "10.0.0.1").
func Host(addr string) string {
	if i := strings.LastIndex(addr, ":"); i > 0 {
		return addr[:i]
	}
	return addr
}

// PoolInfo is the subset of `dmg -j pool query [--show-enabled]` the operator mirrors.
type PoolInfo struct {
	UUID            string `json:"uuid"`
	Label           string `json:"label"`
	State           string `json:"state"`
	TotalTargets    int32  `json:"total_targets"`
	ActiveTargets   int32  `json:"active_targets"`
	DisabledTargets int32  `json:"disabled_targets"`
	Rebuild         struct {
		State string `json:"state"`
	} `json:"rebuild"`
	TierStats []struct {
		Total     int64  `json:"total"`
		Free      int64  `json:"free"`
		MediaType string `json:"media_type"`
	} `json:"tier_stats"`
	EnabledRanks  json.RawMessage `json:"enabled_ranks"`
	DisabledRanks json.RawMessage `json:"disabled_ranks"`
	// DeadRanks are pool ranks the system reports down (dmg pool query -t, DAOS 2.8).
	DeadRanks json.RawMessage `json:"dead_ranks"`
}

// Totals sums the storage tiers.
func (p *PoolInfo) Totals() (total, free int64) {
	for _, t := range p.TierStats {
		total += t.Total
		free += t.Free
	}
	return total, free
}

// PoolQuery parses `dmg -j pool query`.
func PoolQuery(e *Envelope) (*PoolInfo, error) {
	var p PoolInfo
	if len(e.Response) == 0 || string(e.Response) == "null" {
		return nil, fmt.Errorf("pool query: empty response")
	}
	if err := json.Unmarshal(e.Response, &p); err != nil {
		return nil, fmt.Errorf("pool query response: %w", err)
	}
	return &p, nil
}

// PoolProp returns one property from `dmg -j pool get-prop <pool> <name>`, whose
// response is a list of {name, description, value}. Enumerated properties such as
// reintegration come back as their names ("incremental"); found is false when the
// response does not carry name.
func PoolProp(e *Envelope, name string) (value string, found bool, err error) {
	if len(e.Response) == 0 || string(e.Response) == "null" {
		return "", false, fmt.Errorf("pool get-prop: empty response")
	}
	var props []struct {
		Name  string          `json:"name"`
		Value json.RawMessage `json:"value"`
	}
	if err := json.Unmarshal(e.Response, &props); err != nil {
		return "", false, fmt.Errorf("pool get-prop response: %w", err)
	}
	for _, p := range props {
		if p.Name != name {
			continue
		}
		var str string
		if json.Unmarshal(p.Value, &str) == nil {
			return str, true, nil
		}
		return string(p.Value), true, nil
	}
	return "", false, nil
}

// Ranks decodes a rank set that dmg emits either as a JSON array or as a
// range string such as "[0-3,5]".
func Ranks(raw json.RawMessage) []int32 {
	if len(raw) == 0 || string(raw) == "null" {
		return nil
	}
	var arr []int32
	if err := json.Unmarshal(raw, &arr); err == nil {
		if len(arr) == 0 {
			return nil
		}
		sort.Slice(arr, func(i, j int) bool { return arr[i] < arr[j] })
		return arr
	}
	var str string
	if err := json.Unmarshal(raw, &str); err != nil {
		return nil
	}
	str = strings.Trim(strings.TrimSpace(str), "[]")
	if str == "" {
		return nil
	}
	var out []int32
	for _, part := range strings.Split(str, ",") {
		var lo, hi int32
		switch n, _ := fmt.Sscanf(part, "%d-%d", &lo, &hi); n {
		case 2:
			for r := lo; r <= hi; r++ {
				out = append(out, r)
			}
		case 1:
			out = append(out, lo)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i] < out[j] })
	return out
}

// PoolCreate parses `dmg -j pool create` (control.PoolCreateResp).
func PoolCreate(e *Envelope) (uuid string, tgtRanks []int32, err error) {
	var r struct {
		UUID     string  `json:"uuid"`
		TgtRanks []int32 `json:"tgt_ranks"`
	}
	if len(e.Response) == 0 || string(e.Response) == "null" {
		return "", nil, fmt.Errorf("pool create: empty response")
	}
	if err := json.Unmarshal(e.Response, &r); err != nil {
		return "", nil, fmt.Errorf("pool create response: %w", err)
	}
	return r.UUID, r.TgtRanks, nil
}

// ContainerInfo is `daos -j cont query` / `daos -j cont create` output.
type ContainerInfo struct {
	PoolUUID         string `json:"pool_uuid"`
	UUID             string `json:"container_uuid"`
	Label            string `json:"container_label"`
	RedundancyFactor int32  `json:"redundancy_factor"`
	Type             string `json:"container_type"`
	Health           string `json:"health"`
	ChunkSize        int64  `json:"chunk_size"`
	DirObjectClass   string `json:"dir_object_class"`
	FileObjectClass  string `json:"file_object_class"`
	// SpaceUsedBytes is only in the exastor extended edition's output (container
	// space accounting for space_limit); nil means upstream DAOS.
	SpaceUsedBytes *uint64 `json:"space_used_bytes"`
}

// ContainerQuery parses `daos -j cont query` (also the create output, same struct).
func ContainerQuery(e *Envelope) (*ContainerInfo, error) {
	var c ContainerInfo
	if len(e.Response) == 0 || string(e.Response) == "null" {
		return nil, fmt.Errorf("container query: empty response")
	}
	if err := json.Unmarshal(e.Response, &c); err != nil {
		return nil, fmt.Errorf("container query response: %w", err)
	}
	return &c, nil
}

// SnapshotInfo is one entry of `daos -j cont list-snaps`, and the response of
// `daos -j cont create-snap`.
type SnapshotInfo struct {
	Epoch     uint64 `json:"epoch"`
	Timestamp string `json:"timestamp"`
	Name      string `json:"name,omitempty"`
}

// Snapshots parses `daos -j cont list-snaps`; a container without snapshots
// answers null.
func Snapshots(e *Envelope) ([]SnapshotInfo, error) {
	if len(e.Response) == 0 || string(e.Response) == "null" {
		return nil, nil
	}
	var out []SnapshotInfo
	if err := json.Unmarshal(e.Response, &out); err != nil {
		return nil, fmt.Errorf("snapshot list response: %w", err)
	}
	return out, nil
}

// SnapshotCreated parses `daos -j cont create-snap`.
func SnapshotCreated(e *Envelope) (*SnapshotInfo, error) {
	if len(e.Response) == 0 || string(e.Response) == "null" {
		return nil, fmt.Errorf("snapshot create: empty response")
	}
	var s SnapshotInfo
	if err := json.Unmarshal(e.Response, &s); err != nil {
		return nil, fmt.Errorf("snapshot create response: %w", err)
	}
	if s.Epoch == 0 {
		return nil, fmt.Errorf("snapshot create: no epoch in response")
	}
	return &s, nil
}

// hlcStartSec and hlcNsec are D_HLC_START_SEC and D_HLC_NSEC (src/gurt/hlc.c).
const (
	hlcStartSec = 1609459200
	hlcNsec     = 16
)

// HLCTime converts a DAOS epoch (hybrid logical clock) to wall time, as
// d_hlc2unixnsec does.
func HLCTime(epoch uint64) time.Time {
	return time.Unix(hlcStartSec, int64(epoch/hlcNsec)).UTC()
}

// ShellQuote quotes s for a POSIX shell.
func ShellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// WithACLFile wraps a command so that the ACL entries are written to path first.
// Empty entries return the command unchanged.
func WithACLFile(entries []string, path string, command []string) []string {
	if len(entries) == 0 {
		return command
	}
	var b strings.Builder
	b.WriteString("printf '%s\\n'")
	for _, e := range entries {
		b.WriteString(" " + ShellQuote(e))
	}
	b.WriteString(" > " + ShellQuote(path) + " && exec")
	for _, c := range command {
		b.WriteString(" " + ShellQuote(c))
	}
	return []string{"bash", "-c", b.String()}
}

// RankResult is one rank's outcome from `dmg system drain|exclude|reintegrate`.
// DAOS 2.8 answers with two different shapes: exclude/reintegrate return
// {"Results": [{Rank, Errored, Msg, state}]} (member results) while drain
// returns {"responses": [{id, results: [{rank, errored, msg}]}]} (per pool).
type RankResult struct {
	Rank    int32
	Errored bool
	Msg     string
	State   string
	Pool    string // set for the per-pool shape
}

// RankOp parses the response of a rank operation.
func RankOp(e *Envelope) ([]RankResult, error) {
	if len(e.Response) == 0 || string(e.Response) == "null" {
		return nil, nil
	}
	var perPool struct {
		Responses []struct {
			ID      string `json:"id"`
			Results []struct {
				Rank    int32  `json:"rank"`
				Errored bool   `json:"errored"`
				Msg     string `json:"msg"`
			} `json:"results"`
		} `json:"responses"`
	}
	if err := json.Unmarshal(e.Response, &perPool); err == nil && len(perPool.Responses) > 0 {
		var out []RankResult
		for _, p := range perPool.Responses {
			for _, r := range p.Results {
				out = append(out, RankResult{Rank: r.Rank, Errored: r.Errored, Msg: r.Msg, Pool: p.ID})
			}
		}
		sortRanks(out)
		return out, nil
	}
	var members struct {
		Results []struct {
			Rank    int32  `json:"Rank"`
			Errored bool   `json:"Errored"`
			Msg     string `json:"Msg"`
			State   string `json:"state"`
		} `json:"Results"`
	}
	if err := json.Unmarshal(e.Response, &members); err != nil {
		return nil, fmt.Errorf("rank operation response: %w", err)
	}
	out := make([]RankResult, 0, len(members.Results))
	for _, r := range members.Results {
		out = append(out, RankResult{Rank: r.Rank, Errored: r.Errored, Msg: r.Msg, State: r.State})
	}
	sortRanks(out)
	return out, nil
}

func sortRanks(r []RankResult) {
	sort.Slice(r, func(i, j int) bool {
		if r[i].Rank != r[j].Rank {
			return r[i].Rank < r[j].Rank
		}
		return r[i].Pool < r[j].Pool
	})
}
