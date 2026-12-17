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
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	daosv1alpha1 "github.com/gluesys/daos-operator/api/v1alpha1"
	"github.com/gluesys/daos-operator/internal/dmg"
)

// Engine restart (design §13 #24).
//
// daos_server restarts an engine only after the engine terminated itself (DAOS 2.8
// engine_self_terminated). An engine that crashes -- signal 11 in libfabric verbs at start,
// seen on a recreated server pod (CI, 2026-10-05 exaci5-3b) -- stays down while daos_server
// and the pod stay up, so the rank never returns and a later reintegrate only times out.
// A liveness probe cannot tell that crash from an engine the upgrade stopped on purpose
// (dmg system stop): the difference is the rank state, which only the management service
// knows. So the operator asks DAOS to start it: `dmg system start --ranks=N` starts only
// engines that are not running (StartRanks skips started ones) and the management service
// leaves admin-excluded ranks alone. A stopped rank (dmg system stop) is never a candidate.
//
// That start cannot help when the engine died before it reported ready: daos_server 2.8 then
// waits in waitReady for a signal that never comes, never handles the exit, and every later
// start times out after 5 minutes (CI lane A, 2026-10-06: engine restarted by dmg crashed at
// start, #24). Only a new daos_server clears it, so a start that times out or fails per rank
// restarts that node's server pod -- unless another rank on the node is still joined: the pod
// would take a healthy engine down with it, and that is left to a human.
//
// The start does nothing for an engine that is still running but that the management service
// marked excluded: a network partition, where SWIM excluded the ranks it could not reach and
// the link came back with the engines alive (a GPU test bed, 2026-12-17: rank 4 and 5 stayed excluded
// for 5 h until a human ran dmg system stop --force and start). The start then answers "no
// errors" and the rank stays excluded. So when a start DAOS accepted for an excluded rank
// left it excluded, the next attempt stops that engine first (`dmg system stop --force
// --ranks=N`, then start): a fresh engine asks to join, which the management service grants to
// an excluded (not admin-excluded) rank. Only the rank's own engine is stopped, and it was
// already out of the system.
//
// An attempt dmg could not deliver (the management service did not answer) is not counted:
// DAOS never saw it. After engineRestartMax attempts the operator says so and keeps trying
// every engineRestartSlowInterval, for an outage outlasts the fast attempts: the test bed's ranks
// used all three while the link was still down.
//
// It only starts engines. Pool membership stays a human's decision (#20): a rank that comes
// back excluded from a pool still needs `kubectl daos rank reintegrate`.

const (
	jobEngineStartSuffix  = "-dmg-enginestart"
	jobEngineBounceSuffix = "-dmg-enginebounce"
)

var (
	// a rank down this long gets its first start; covers an engine that is still starting
	engineRestartGrace = 2 * time.Minute
	// between starts of the same rank, as DAOS's own auto-restart (engine_auto_restart_min_delay)
	engineRestartInterval = 5 * time.Minute
	// starts per rank before the operator says it gave up and slows down
	engineRestartMax = 3
	// between attempts after engineRestartMax
	engineRestartSlowInterval = 30 * time.Minute
)

// rank states whose engine may have died: errored (engine_died event) and excluded (SWIM,
// or an engine that crashed before it rejoined). stopped and adminexcluded are deliberate.
var engineRestartStates = map[string]bool{"errored": true, "excluded": true}

// In memory, per system and rank, like the probe hold: a restart of the operator starts over.
type engineRestartTrack struct {
	downSince time.Time
	lastTry   time.Time
	tries     int
	gaveUp    bool
	state     string // rank state at the last look
	// a start DAOS accepted while the rank was excluded: if it is still excluded at the next
	// attempt, its engine is running and that attempt stops it first
	bounce bool
	// this operator stopped the rank (stop, then start): while it stays "stopped" -- the start
	// did not come through -- it is a candidate, though a stopped rank is otherwise deliberate
	stoppedByUs bool
}

// engineRestartJob is the Job in flight for a system.
type engineRestartJob struct {
	ranks  string
	bounce bool // stop --force, then start
}

var (
	engineRestartMu      sync.Mutex
	engineRestartRanks   = map[string]map[int32]*engineRestartTrack{} // system -> rank
	engineRestartRunning = map[string]engineRestartJob{}              // system -> the Job in flight
)

func resetEngineRestarts() {
	engineRestartMu.Lock()
	defer engineRestartMu.Unlock()
	engineRestartRanks = map[string]map[int32]*engineRestartTrack{}
	engineRestartRunning = map[string]engineRestartJob{}
}

// engineRestartCandidates lists the ranks whose engine looks dead while its server pod is
// Ready. Nothing is a candidate while a human rank operation is requested or running (the
// annotation stays until its Job finished).
func engineRestartCandidates(sys *daosv1alpha1.DaosSystem, status *daosv1alpha1.DaosSystemStatus, ourStops map[int32]bool) []daosv1alpha1.RankStatus {
	if !serverEnabled(sys) || !membershipKnown(status) {
		return nil
	}
	if _, ok := sys.Annotations[daosv1alpha1.AnnotationRankOp]; ok {
		return nil
	}
	ready := map[string]bool{}
	for _, nc := range status.NodeConfigs {
		ready[nc.Node] = nc.Workload != "" && nc.ServerReady
	}
	var out []daosv1alpha1.RankStatus
	for _, rk := range status.Ranks {
		if (engineRestartStates[rk.State] || (rk.State == "stopped" && ourStops[rk.Rank])) && ready[rk.Node] {
			out = append(out, rk)
		}
	}
	return out
}

// reconcileEngineRestart starts engines that died under a Ready server pod. It returns how
// soon to look again; 0 means nothing is pending.
func (r *DaosSystemReconciler) reconcileEngineRestart(ctx context.Context, sys *daosv1alpha1.DaosSystem, ns string, status *daosv1alpha1.DaosSystemStatus) (time.Duration, error) {
	if r.Dmg == nil {
		return 0, nil
	}
	now := time.Now()

	engineRestartMu.Lock()
	tracks := engineRestartRanks[sys.Name]
	if tracks == nil {
		tracks = map[int32]*engineRestartTrack{}
		engineRestartRanks[sys.Name] = tracks
	}
	ourStops := map[int32]bool{}
	for _, rk := range status.Ranks {
		if t := tracks[rk.Rank]; t != nil && t.stoppedByUs {
			if rk.State == "stopped" {
				ourStops[rk.Rank] = true
			} else {
				t.stoppedByUs = false
			}
		}
	}
	cands := engineRestartCandidates(sys, status, ourStops)
	// a rank that joined (or left the membership) starts over next time it goes down; one that
	// is only out of the candidates for now -- its pod restarting -- keeps its count
	stillDown := map[int32]bool{}
	for _, rk := range status.Ranks {
		if rk.State != memberJoined {
			stillDown[rk.Rank] = true
		}
	}
	for _, rk := range cands {
		if tracks[rk.Rank] == nil {
			tracks[rk.Rank] = &engineRestartTrack{downSince: now}
		}
		tracks[rk.Rank].state = rk.State
	}
	for rank := range tracks {
		if !stillDown[rank] {
			delete(tracks, rank)
		}
	}
	job, running := engineRestartRunning[sys.Name]
	var due, bounce []int32
	var gaveUp []string
	slow := false
	next := time.Duration(0)
	if !running {
		for _, rk := range cands {
			t := tracks[rk.Rank]
			switch {
			case now.Sub(t.downSince) < engineRestartGrace:
				next = minRequeue(next, engineRestartGrace-now.Sub(t.downSince))
				continue
			case t.tries >= engineRestartMax:
				if !t.gaveUp {
					t.gaveUp = true
					gaveUp = append(gaveUp, fmt.Sprintf("rank %d (%s, on %s)", rk.Rank, rk.State, rk.Node))
				}
				if now.Sub(t.lastTry) < engineRestartSlowInterval {
					next = minRequeue(next, engineRestartSlowInterval-now.Sub(t.lastTry))
					continue
				}
				slow = true
			case t.tries > 0 && now.Sub(t.lastTry) < engineRestartInterval:
				next = minRequeue(next, engineRestartInterval-now.Sub(t.lastTry))
				continue
			}
			if t.bounce && rk.State == "excluded" {
				bounce = append(bounce, rk.Rank)
			} else {
				due = append(due, rk.Rank)
			}
		}
		// one kind of Job at a time; the other ranks are due again on the next pass
		if len(bounce) > 0 {
			due = bounce
		}
		if len(due) > 0 {
			sort.Slice(due, func(a, b int) bool { return due[a] < due[b] })
			job = engineRestartJob{ranks: rankList(due), bounce: len(bounce) > 0}
			running = true
			engineRestartRunning[sys.Name] = job
			for _, rank := range due {
				tracks[rank].tries++
				tracks[rank].lastTry = now
			}
		}
	}
	tries := map[int32]int{}
	for rank, t := range tracks {
		tries[rank] = t.tries
	}
	engineRestartMu.Unlock()

	for _, g := range gaveUp {
		r.event(sys, corev1.EventTypeWarning, "EngineRestartGaveUp", fmt.Sprintf("%s still down after %d start attempt(s); "+
			"the operator tries again every %s. Read the engine log on that node (%s). If its engine is running "+
			"and the rank joined but a pool still lists it down, that pool waits for kubectl daos rank reintegrate",
			g, engineRestartMax, engineRestartSlowInterval, "/var/log/daos/daos_engine.*.log"))
	}
	noteEngineRestarts(status, cands, tries)
	if !running {
		return next, nil
	}
	if len(due) > 0 {
		why := "the engine is down while its server pod is Ready"
		cmd := "dmg system start --ranks=" + job.ranks
		if job.bounce {
			why = "the rank stayed excluded after a start DAOS accepted, so its engine is running outside the system"
			cmd = "dmg system stop --force --ranks=" + job.ranks + ", then start"
		}
		if slow {
			why += fmt.Sprintf(" (attempt after giving up; every %s)", engineRestartSlowInterval)
		}
		r.event(sys, corev1.EventTypeNormal, "EngineRestartRequested", cmd+": "+why)
	}

	var res *dmg.Result
	var err error
	if job.bounce {
		res, err = r.runDmgThen(ctx, sys, ns, jobEngineBounceSuffix, []string{"system", "start", "--ranks=" + job.ranks},
			"system", "stop", "--force", "--ranks="+job.ranks)
	} else {
		res, err = r.runDmg(ctx, sys, ns, jobEngineStartSuffix, "system", "start", "--ranks="+job.ranks)
	}
	if err != nil {
		return 0, fmt.Errorf("engine start job: %w", err)
	}
	if !res.Done {
		return requeueProbe, nil
	}
	engineRestartMu.Lock()
	delete(engineRestartRunning, sys.Name)
	engineRestartMu.Unlock()
	// the membership we report next comes from dmg system query, not from here
	clearProbeHold(sys.Name)

	out := engineStartOutcome(res, job)
	engineRestartMu.Lock()
	for rank := range parseRankSet(job.ranks) {
		t := engineRestartRanks[sys.Name][rank]
		if t == nil {
			continue
		}
		if job.bounce && out.stopped[rank] {
			// the stop went through, whatever became of the start; a rank whose stop failed
			// is not marked, so a stop someone else makes later stays theirs
			t.stoppedByUs = true
		}
		switch {
		case out.unreachable:
			// DAOS never saw the start: not an attempt
			if t.tries > 0 {
				t.tries--
			}
		case job.bounce:
			t.bounce = false
		case out.ok && t.state == "excluded":
			t.bounce = true
		}
	}
	engineRestartMu.Unlock()
	typ, reason := corev1.EventTypeNormal, "EngineRestartSent"
	if !out.ok {
		typ, reason = corev1.EventTypeWarning, "EngineRestartFailed"
	}
	r.event(sys, typ, reason, out.msg)
	if out.stuck != "" {
		if err := r.restartStuckServers(ctx, sys, ns, status, out.stuck, job.ranks); err != nil {
			return 0, err
		}
	}
	return requeueProbe, nil
}

// restartStuckServers deletes the server pod of each node whose engines the start could not
// bring back (ranks), when no rank on that node is joined or was just started without an
// error (the rest of requested). The StatefulSet recreates the pod.
func (r *DaosSystemReconciler) restartStuckServers(ctx context.Context, sys *daosv1alpha1.DaosSystem, ns string, status *daosv1alpha1.DaosSystemStatus, ranks, requested string) error {
	want, asked := parseRankSet(ranks), parseRankSet(requested)
	stuck, healthy := map[string][]int32{}, map[string]bool{}
	for _, rk := range status.Ranks {
		switch {
		case want[rk.Rank]:
			stuck[rk.Node] = append(stuck[rk.Node], rk.Rank)
		case rk.State == memberJoined, asked[rk.Rank]:
			// a requested rank whose start reported no error may be joining as we speak
			healthy[rk.Node] = true
		}
	}
	pods, err := r.serverPods(ctx, sys, ns)
	if err != nil {
		return err
	}
	nodes := make([]string, 0, len(stuck))
	for n := range stuck {
		nodes = append(nodes, n)
	}
	sort.Strings(nodes)
	for _, node := range nodes {
		rs := rankList(stuck[node])
		if healthy[node] {
			r.event(sys, corev1.EventTypeWarning, "EngineRestartNeedsPodRestart", fmt.Sprintf("rank(s) %s on %s did not start and "+
				"daos_server may be stuck on them; restarting the server pod would also stop the joined engine(s) there, "+
				"so the operator leaves it: delete the pod when that is acceptable", rs, node))
			continue
		}
		for i := range pods {
			p := &pods[i]
			if p.Labels[daosv1alpha1.LabelNode] != node || !p.DeletionTimestamp.IsZero() {
				continue
			}
			if err := r.Delete(ctx, p); client.IgnoreNotFound(err) != nil {
				return err
			}
			r.event(sys, corev1.EventTypeWarning, "EngineRestartPodDeleted", fmt.Sprintf("rank(s) %s on %s did not start: "+
				"daos_server does not recover an engine that died before it was ready, deleted %s so a new one starts it", rs, node, p.Name))
		}
		// the next start counts from the new pod, not from the start that timed out
		engineRestartMu.Lock()
		for _, rank := range stuck[node] {
			if t := engineRestartRanks[sys.Name][rank]; t != nil {
				t.lastTry = time.Now()
			}
		}
		engineRestartMu.Unlock()
	}
	return nil
}

// engineStartOutcome is what a finished engine start (or stop-then-start) Job said.
type engineStartResult struct {
	msg string
	ok  bool
	// the ranks DAOS was reached for but did not start: all of them when the request
	// timed out, else the ones that reported an error ("" = none)
	stuck string
	// dmg did not reach the management service: DAOS never saw the request
	unreachable bool
	// stop-then-start: the ranks the stop reported stopped without an error
	stopped map[int32]bool
}

// engineStartOutcome summarizes a finished engine start Job. A stop-then-start Job prints two
// envelopes; the start's answer decides, the stop's is only reported.
func engineStartOutcome(res *dmg.Result, job engineRestartJob) engineStartResult {
	cmd := "dmg system start --ranks=" + job.ranks
	if res.Failure != "" && res.Output == "" {
		return engineStartResult{msg: fmt.Sprintf("%s: job failed: %s", cmd, res.Failure)}
	}
	envs, perr := dmg.ParseAll(res.Output)
	if perr != nil || len(envs) == 0 {
		if perr == nil {
			perr = fmt.Errorf("no JSON in dmg output")
		}
		return engineStartResult{msg: fmt.Sprintf("%s: %v", cmd, perr)}
	}
	env := envs[0]
	prefix := ""
	var stopped map[int32]bool
	if job.bounce {
		cmd = "dmg system stop --force --ranks=" + job.ranks + ", then start"
		stopped, prefix = stopOutcome(envs[0])
		if len(envs) < 2 {
			return engineStartResult{msg: fmt.Sprintf("%s: %sthe start printed nothing", cmd, prefix), stopped: stopped}
		}
		env = envs[len(envs)-1]
	}
	if env.Error != nil {
		kind := dmg.Classify(*env.Error)
		return engineStartResult{msg: fmt.Sprintf("%s: %s%s", cmd, prefix, *env.Error), stopped: stopped,
			stuck: stuckIf(strings.Contains(*env.Error, "timed out"), job.ranks), unreachable: kind == dmg.ErrUnreachable}
	}
	results, err := dmg.RankOp(env)
	if err != nil {
		return engineStartResult{msg: fmt.Sprintf("%s: %s%v", cmd, prefix, err), stopped: stopped}
	}
	var failed []string
	var failedRanks []int32
	for _, rr := range results {
		if rr.Errored {
			failed = append(failed, fmt.Sprintf("rank %d: %s", rr.Rank, rr.Msg))
			failedRanks = append(failedRanks, rr.Rank)
		}
	}
	if len(failed) > 0 {
		return engineStartResult{msg: fmt.Sprintf("%s: %s%s", cmd, prefix, strings.Join(failed, "; ")), stuck: rankList(failedRanks), stopped: stopped}
	}
	return engineStartResult{ok: true, stopped: stopped, msg: fmt.Sprintf("%s: %s%d rank result(s), no errors; the next membership query shows whether the engine joined",
		cmd, prefix, len(results))}
}

// noteEngineRestarts appends what the operator did to the EnginesDown message.
func noteEngineRestarts(status *daosv1alpha1.DaosSystemStatus, cands []daosv1alpha1.RankStatus, tries map[int32]int) {
	c := findCond(status, daosv1alpha1.ConditionEnginesReady)
	if c == nil || c.Reason != "EnginesDown" {
		return
	}
	var notes []string
	for _, rk := range cands {
		if n := tries[rk.Rank]; n > 0 {
			notes = append(notes, fmt.Sprintf("rank %d %d/%d", rk.Rank, n, engineRestartMax))
		}
	}
	if len(notes) > 0 {
		c.Message += "; engine start requested by the operator: " + strings.Join(notes, ", ")
	}
}

// stopOutcome reads the stop of a stop-then-start Job: the ranks it stopped without an error,
// and what to say about the rest.
func stopOutcome(env *dmg.Envelope) (map[int32]bool, string) {
	if env.Error != nil {
		return nil, "stop: " + *env.Error + "; "
	}
	results, err := dmg.RankOp(env)
	if err != nil {
		return nil, fmt.Sprintf("stop: %v; ", err)
	}
	stopped := map[int32]bool{}
	var failed []string
	for _, rr := range results {
		if rr.Errored {
			failed = append(failed, fmt.Sprintf("rank %d: %s", rr.Rank, rr.Msg))
		} else {
			stopped[rr.Rank] = true
		}
	}
	if len(failed) > 0 {
		return stopped, "stop: " + strings.Join(failed, "; ") + "; "
	}
	return stopped, ""
}

func stuckIf(cond bool, ranks string) string {
	if cond {
		return ranks
	}
	return ""
}

func rankList(ranks []int32) string {
	s := make([]string, len(ranks))
	for i, r := range ranks {
		s[i] = fmt.Sprintf("%d", r)
	}
	return strings.Join(s, ",")
}
