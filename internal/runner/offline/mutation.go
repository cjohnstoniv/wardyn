// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package offline

import (
	"context"
	"errors"

	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/runnerwire"
	"github.com/cjohnstoniv/wardyn/internal/types"
	"github.com/google/uuid"
)

type mutationKey struct {
	method, ref string
	generation  uuid.UUID
	call        *byte // the call admitted (runner.CallID), so two stops of one ref are two keys; nil for none
}

func (m *Manager) beginMutation(key mutationKey) {
	if m.inflight == nil {
		m.inflight = map[mutationKey]int{}
	}
	m.inflight[key]++
}

func mutationFailure(r localRun, method string) *types.RunnerMutationFailure {
	if r.MutationFailure != nil {
		failure := *r.MutationFailure
		failure.Contained = false
		return &failure
	}
	return &types.RunnerMutationFailure{ID: uuid.New(), Generation: r.Generation, Operation: method}
}

// MutationFinished releases the exact admitted mutation only after its safety
// follow-up. A failed substrate call may have taken effect and cannot clear the
// attempted intent or rely on a fresh lease instead of containment.
func (m *Manager) MutationFinished(ctx context.Context, method, ref string, runID, generation uuid.UUID, cause error) error {
	if method == runnerwire.MethodCreateSandbox {
		if runID == uuid.Nil || ref != "" || generation != uuid.Nil {
			return errors.New("create completion identity mismatch")
		}
		ref = m.expectedRef(runID)
	} else if runID != uuid.Nil {
		return errors.New("ref completion unexpectedly supplies run identity")
	}
	// A refusal for a newer policy generation touched nothing, and the proxy it left is that generation's:
	// it is no failed mutation, whose containment would stop that newer proxy. Nor is any other replace refused before
	// the old proxy was touched: the run keeps it, as the organisation is told, unless the runner stopped it meanwhile.
	// ErrReviveUnsupported keeps its own answer, on which the organisation replaces the proxy another way.
	refused := method == runnerwire.MethodReplaceProxy && runner.ProxyUntouched(cause) && !errors.Is(cause, runner.ErrReviveUnsupported)
	if runner.RefusedForNewerGeneration(cause) || (method == runnerwire.MethodReplaceProxy && runner.ProxyUntouched(cause)) {
		cause = nil
	}
	key := mutationKey{method, ref, generation, runner.CallID(ctx)}
	m.mu.Lock()
	if m.inflight[key] == 0 {
		m.mu.Unlock()
		return errors.New("mutation completion has no matching admission")
	}
	defer func() {
		m.mu.Lock()
		m.finishMutation(key)
		m.mu.Unlock()
	}()
	var err error
	id, r, known := m.findRef(ref)
	var late error
	// A stop, end, kill or proxy stop that succeeded only took away what the disposition takes away: it is not late.
	contains := cause == nil && isContainmentMethod(method)
	if known && !contains && (r.Quarantine != nil || r.Containment != nil) {
		late = errors.New("mutation completed after run containment disposition")
		cause = errors.Join(cause, late)
	}
	if late == nil && refused && known && m.proxyStopped(id, r) {
		m.mu.Unlock()
		return errors.New("the runner has stopped the run's proxy, or is stopping it")
	}
	if late == nil && known && errors.Is(cause, runner.ErrAgentNotStarted) {
		if m.takeBackStart(key, id, r) {
			m.mu.Unlock()
			return nil
		}
		late = errors.New("the refused start could not be taken back")
	}
	if cause != nil && known {
		if method == runnerwire.MethodCreateSandbox {
			r.FailedCreation = true
		} else {
			r.MutationFailure = mutationFailure(r, method)
		}
		m.state.Runs[id] = r
		err = m.save()
	}
	m.mu.Unlock()
	if cause == nil {
		return nil
	}
	if known {
		return errors.Join(late, err, m.CheckLapses(ctx))
	}
	return m.stopper.StopProxy(ctx, ref)
}

// mutationsDrained runs under mu before any retirement absence/seal proof.
func (m *Manager) mutationsDrained(id uuid.UUID) bool {
	ref := m.expectedRef(id)
	for key := range m.inflight {
		if key.ref == ref {
			return false
		}
	}
	return true
}

func (m *Manager) finishMutation(key mutationKey) {
	m.inflight[key]--
	if m.inflight[key] == 0 {
		delete(m.inflight, key)
		delete(m.overtaken, key)
		delete(m.beforeStart, key)
	}
}

// noteBeforeStart keeps the run as it was before the start key recorded its attempt. Callers hold m.mu.
func (m *Manager) noteBeforeStart(key mutationKey, before localRun) {
	if m.beforeStart == nil {
		m.beforeStart = map[mutationKey]localRun{}
	}
	m.beforeStart[key] = before
}

// takeBackStart puts back the execution the start key replaced, once the substrate said the agent was not started
// (runner.ErrAgentNotStarted), so the run's next start is not refused for this one. It reports false, and leaves the
// attempt recorded, when the run changed since or the state cannot be saved; a runner that restarts first keeps the
// attempt too. Callers hold m.mu.
func (m *Manager) takeBackStart(key mutationKey, id uuid.UUID, r localRun) bool {
	before, ok := m.beforeStart[key]
	if !ok || key.method != runnerwire.MethodStart || r.Generation != key.generation || r.ExecID != "" || r.MutationFailure != nil {
		return false
	}
	attempted := r
	r.Generation, r.ExecID, r.Exit, r.ExitAcked = before.Generation, before.ExecID, before.Exit, before.ExitAcked
	delete(r.Executions, key.generation)
	m.state.Runs[id] = r
	if m.save() == nil {
		return true
	}
	attempted.Executions[key.generation] = key.method
	m.state.Runs[id] = attempted
	return false
}

// overtakeStops marks every stop, end or kill of ref still in flight as overtaken by the proxy replace whose
// success AfterRefCall is recording: such a stop may have acted only on the proxy the replace removed, so its
// success records no ProxyStoppedAt over the new proxy's (#4656). The mark is each call's own, so a stop admitted
// after the replace records its own. Callers hold m.mu.
func (m *Manager) overtakeStops(ref string) {
	for key := range m.inflight {
		if key.ref == ref && isContainmentMethod(key.method) {
			if m.overtaken == nil {
				m.overtaken = map[mutationKey]bool{}
			}
			m.overtaken[key] = true
		}
	}
}
