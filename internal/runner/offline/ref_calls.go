// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package offline

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/runnerwire"
	"github.com/google/uuid"
)

func (m *Manager) findRef(ref string) (uuid.UUID, localRun, bool) {
	for id, r := range m.state.Runs {
		if r.Ref == ref && ref != "" {
			return id, r, true
		}
	}
	return uuid.Nil, localRun{}, false
}

// HoldsSandbox reports whether localRef is a sandbox this runner created and
// has not retired.
func (m *Manager) HoldsSandbox(localRef string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	_, r, ok := m.findRef(localRef)
	return ok && !r.Retired
}

// CoversRef is runneragent.Config.Covered: whether Status can observe localRef's sandbox now. A run this
// runner holds is covered when the substrate covers its machine kind (coversKind); any other ref is, and
// goes on to the dispatcher's ownership proof.
func (m *Manager) CoversRef(localRef string) bool {
	m.mu.Lock()
	_, r, ok := m.findRef(localRef)
	m.mu.Unlock()
	return !ok || m.coversKind(r.MachineKind)
}

// refusesExecution is the one refusal an agent execution, start, proxy replacement, selftest and
// local attach share: the runner offline or revoked, or the run failed, contained (by the org or by a local
// operator on this host), quarantined, mid-failure or past its lease. Callers hold m.mu.
func (m *Manager) refusesExecution(id uuid.UUID, r localRun) bool {
	return m.executionRefusal(id, r) != ""
}

// executionRefusal is why refusesExecution refuses the run, or "" when it does not: the first of its
// conditions that holds, in plain words. Callers hold m.mu.
func (m *Manager) executionRefusal(id uuid.UUID, r localRun) string {
	switch {
	case !m.online:
		return "the runner is offline"
	case m.state.Revoked:
		return "the runner is revoked"
	case r.FailedCreation:
		return "its creation failed"
	case r.ContainmentOnly:
		return "it is held for containment only"
	case r.Quarantine != nil:
		return "it is quarantined"
	case r.Containment != nil:
		return "the organisation contained it"
	case r.MutationFailure != nil:
		return "it is failing: a change to it did not complete"
	case r.LocalContain != nil:
		return "a local operator contained it on this host"
	case m.expired(id):
		return "its lease is past"
	}
	return ""
}

// refusedAfterCall is the recheck after an execution, start or proxy replacement returned: refusesExecution's
// conditions but the containment-only one, which this recheck has never carried. Callers hold m.mu.
func (m *Manager) refusedAfterCall(id uuid.UUID, r localRun) bool {
	return !m.online || m.state.Revoked || r.FailedCreation || r.Quarantine != nil || r.Containment != nil || r.MutationFailure != nil || r.LocalContain != nil || m.expired(id)
}

// AttachRef is run id's local sandbox ref for a local attach, or "" when the runner holds no such
// run, has retired it, or would refuse it an execution. It maps a run to its sandbox only; the
// org's grant admits.
func (m *Manager) AttachRef(id uuid.UUID) string {
	m.mu.Lock()
	defer m.mu.Unlock()
	r, ok := m.state.Runs[id]
	if !ok || r.Ref == "" || r.Retired || m.refusesExecution(id, r) {
		return ""
	}
	return r.Ref
}

// BeforeRefCall refuses any start, revive or agent execution without the
// authenticated connection's live lease. Containment never needs permission.
func (m *Manager) BeforeRefCall(ctx context.Context, method, ref string, generation uuid.UUID) (err error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	id, r, ok := m.findRef(ref)
	defer func() {
		if err != nil && ok && method == runnerwire.MethodReplaceProxy && m.proxyStopped(id, r) {
			err = fmt.Errorf("%w: %w", runner.ErrProxyReplaceFailed, err) // the refusal does not leave the run a proxy
		}
	}()
	if err := ctx.Err(); err != nil {
		return err
	}
	if !isContainmentMethod(method) {
		if err := m.ensureDurable(); err != nil {
			if ok && method == runnerwire.MethodStart && r.Executions[generation] == "" {
				return fmt.Errorf("%w: %w", runner.ErrAgentNotStarted, err)
			}
			return err
		}
	}
	if !ok {
		if isContainmentMethod(method) {
			m.beginMutation(mutationKey{method, ref, generation, runner.CallID(ctx)})
			return nil
		}
		return errors.New("runner reference has no durable binding")
	}
	before := r
	if r.ContainmentOnly && method != runnerwire.MethodKill && method != runnerwire.MethodStopProxy {
		return errors.New("containment-only identity refuses this operation")
	}
	switch method {
	case runnerwire.MethodExec, runnerwire.MethodStart, runnerwire.MethodReplaceProxy:
		if m.refusesExecution(id, r) {
			return runner.ErrRunnerOffline
		}
	}
	key := mutationKey{method, ref, generation, runner.CallID(ctx)}
	if method == runnerwire.MethodExec || method == runnerwire.MethodStart {
		if generation == uuid.Nil || r.Lease.ExecutionGeneration != generation {
			return errors.New("execution generation does not match authenticated lease")
		}
		if r.Executions[generation] != "" {
			return errors.New("execution generation already attempted; reconcile its durable result")
		}
		if r.Executions == nil {
			r.Executions = map[uuid.UUID]string{}
		}
		r.Executions[generation] = method
		r.Generation = generation
		r.ExecID = ""
		r.Exit = nil
		r.ExitAcked = false
		m.state.Runs[id] = r
		if method == runnerwire.MethodStart {
			m.noteBeforeStart(key, before)
		}
		if err := m.save(); err != nil {
			// The start is never sent. Only an attempt taken back in the saved state too is answered as not started.
			if m.takeBackStart(key, id, r) {
				err = fmt.Errorf("%w: %w", runner.ErrAgentNotStarted, err)
			}
			delete(m.beforeStart, key)
			return err
		}
	}
	m.beginMutation(key)
	return nil
}

// CheckSelftest admits a BYOI selftest on ref only under the live lease an
// Exec would need, and only while its generation is the lease's and not yet
// attempted. It records nothing: the selftest is not that execution.
func (m *Manager) CheckSelftest(ctx context.Context, ref string, generation uuid.UUID) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := m.ensureDurable(); err != nil {
		return err
	}
	id, r, ok := m.findRef(ref)
	if !ok {
		return errors.New("runner reference has no durable binding")
	}
	if m.refusesExecution(id, r) {
		return runner.ErrRunnerOffline
	}
	if generation == uuid.Nil || r.Lease.ExecutionGeneration != generation || r.Executions[generation] != "" {
		return errors.New("selftest generation is not the lease's unattempted execution")
	}
	return nil
}

// CheckStageInputs admits the staging of a run's inputs on ref under the same terms as CheckSelftest: a durable
// binding, a lease the run could still execute under, and the lease's own generation, not yet attempted. It
// records nothing: the staging is not that execution. It answers the binding's run id, which is what the runner
// stages for, so the org's call never names one.
func (m *Manager) CheckStageInputs(ctx context.Context, ref string, generation uuid.UUID) (uuid.UUID, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return uuid.Nil, err
	}
	if err := m.ensureDurable(); err != nil {
		return uuid.Nil, err
	}
	id, r, ok := m.findRef(ref)
	if !ok {
		return uuid.Nil, errors.New("runner reference has no durable binding")
	}
	if m.refusesExecution(id, r) {
		return uuid.Nil, runner.ErrRunnerOffline
	}
	if generation == uuid.Nil || r.Lease.ExecutionGeneration != generation || r.Executions[generation] != "" {
		return uuid.Nil, errors.New("input staging generation is not the lease's unattempted execution")
	}
	return id, nil
}

// CheckRelease is runneragent.Config.CheckRelease: it admits a release_gate or await_gated_start on ref
// only while the runner's state is saved and the run could be given an execution (refusesExecution), and
// otherwise refuses, naming why. It records nothing, not even the pending save BeforeRefCall would retry:
// the record of a release is the held pod's own annotation.
func (m *Manager) CheckRelease(ctx context.Context, ref string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	if m.dirty {
		return runnerwire.Refuse("the runner's state is not yet saved; a held agent is released only once it is")
	}
	id, r, ok := m.findRef(ref)
	if !ok {
		return runnerwire.Refuse("runner reference has no durable binding")
	}
	if why := m.executionRefusal(id, r); why != "" {
		return runnerwire.Refuse("this run may not start its agent: %s", why)
	}
	return nil
}

// AfterRefCall records real substrate changes before the org receives success.
// A durable-state failure contains the proxy even when the wire call was lost.
func (m *Manager) AfterRefCall(ctx context.Context, method, ref, execID string, generation uuid.UUID) error {
	m.mu.Lock()
	id, r, ok := m.findRef(ref)
	var err error
	if !ok {
		if isContainmentMethod(method) {
			m.mu.Unlock()
			return nil
		}
		err = errors.New("runner reference has no durable binding")
	} else {
		switch method {
		case runnerwire.MethodExec, runnerwire.MethodStart:
			if generation == uuid.Nil || r.Generation != generation || r.Executions[generation] != method {
				err = errors.New("execution result has no matching durable intent")
				break
			}
			if r.ExecID != "" && r.ExecID != execID && !(execID == "" && r.ExecID == runner.MainProcessExecID) {
				err = errors.New("execution handle changed")
				break
			}
			if execID == "" {
				execID = runner.MainProcessExecID
			}
			r.ExecID = execID
			r.Exit = nil
			r.ExitAcked = false
		case runnerwire.MethodReplaceProxy:
			r.ProxyStoppedAt = nil
			m.overtakeStops(ref)
		case runnerwire.MethodStopProxy, runnerwire.MethodStop, runnerwire.MethodKill, runnerwire.MethodEnd:
			// A stop a revive overtook may have stopped only the proxy the revive replaced (#4656).
			if !m.overtaken[mutationKey{method, ref, generation, runner.CallID(ctx)}] {
				at := m.now().UTC()
				r.ProxyStoppedAt = &at
			}
		}
		if err == nil {
			m.state.Runs[id] = r
			err = m.save()
		}
	}
	if err == nil && (method == runnerwire.MethodStart || method == runnerwire.MethodReplaceProxy || method == runnerwire.MethodExec) && m.refusedAfterCall(id, r) {
		err = runner.ErrRunnerOffline
	}
	if err != nil && ok {
		current := m.state.Runs[id]
		current.MutationFailure = mutationFailure(current, method)
		m.state.Runs[id] = current
		err = errors.Join(err, m.save())
	}
	m.mu.Unlock()
	if err == nil {
		return nil
	}
	safety, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	defer cancel()
	if ok {
		return errors.Join(err, m.CheckLapses(safety))
	}
	return errors.Join(err, m.stopper.StopProxy(safety, ref))
}

func isContainmentMethod(method string) bool {
	switch method {
	case runnerwire.MethodStop, runnerwire.MethodKill, runnerwire.MethodEnd, runnerwire.MethodStopProxy:
		return true
	}
	return false
}
