// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package offline

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"os"
	"time"

	"github.com/cjohnstoniv/wardyn/internal/runnerwire"
	"github.com/cjohnstoniv/wardyn/internal/types"
	"github.com/google/uuid"
)

type localRun struct {
	Retirement      *types.RunnerRetirement      `json:"retirement,omitempty"`
	Retired         bool                         `json:"retired,omitempty"`
	Containment     *types.RunnerMutationFailure `json:"containment,omitempty"`
	LeaseAfter      time.Time                    `json:"lease_after,omitempty"`
	Quarantine      *types.RunnerQuarantine      `json:"quarantine,omitempty"`
	QuarantinedAt   *time.Time                   `json:"quarantined_at,omitempty"`
	EvidenceErased  bool                         `json:"evidence_erased,omitempty"`
	ContainmentOnly bool                         `json:"containment_only,omitempty"`
	Generation      uuid.UUID                    `json:"generation,omitempty"`
	Executions      map[uuid.UUID]string         `json:"executions,omitempty"`
	MutationFailure *types.RunnerMutationFailure `json:"mutation_failure,omitempty"`
	FailedCreation  bool                         `json:"failed_creation,omitempty"`
	ExecID          string                       `json:"exec_id,omitempty"`
	RunID           uuid.UUID                    `json:"run_id"`
	Ref             string                       `json:"ref"`
	Lease           runnerwire.Lease             `json:"lease"`
	// LapseBy is when Lease lapses on this runner's wall clock, the sooner of its token and ends_at legs, as of
	// the last lease. A restart's provisional deadline (ProvisionalDeadlines) is never later than it on Docker,
	// nor more than RunTokenLapseAfter after the restart; with self-lapsing proxies (k8s) it is never later
	// than it or restart + restartReadyGrace, whichever is later.
	LapseBy time.Time `json:"lapse_by,omitzero"`
	// CreateDone is set by Created once the create finished and its ref is bound. A Docker restart gives a
	// provisional deadline only to such a run: an interrupted create may have left a partial proxy, which is
	// contained at once. A state file written before this field reads false, which contains as before.
	CreateDone     bool                  `json:"create_done,omitempty"`
	ProxyStoppedAt *time.Time            `json:"proxy_stopped_at,omitempty"`
	Exit           *runnerwire.AgentExit `json:"exit,omitempty"`
	ExitAcked      bool                  `json:"exit_acked,omitempty"`
	// MovedAway is the sandbox the organisation said this run was moved away from (MoveUnbound): while it
	// is still Ref, the run is left out of the run state this runner reports.
	MovedAway string `json:"moved_away,omitempty"`
	// Substrate is the k8s runner's per-run evidence record (internal/runner/k8s), opaque here and
	// written only by this file's atomic save.
	Substrate json.RawMessage `json:"substrate,omitempty"`
	// ProxyExited is the durable obligation that the run's self-lapsing proxy will not serve again
	// (design K1 §6.2 P1). Leases never clear it.
	ProxyExited *proxyExit `json:"proxy_exited,omitempty"`
	// ContainmentPending holds a run whose proxy is not proven stopped (design K1 §3.1 Q2).
	ContainmentPending *runnerwire.ContainmentPending `json:"containment_pending,omitempty"`
	// TeardownUnconfirmed holds a run whose pending kill or end the substrate could not see finish
	// (runner.TeardownUnconfirmedError): that action was refused, and each session's Pending makes the
	// call again until it finishes (retryUnconfirmedTeardowns).
	TeardownUnconfirmed *teardownHold `json:"teardown_unconfirmed,omitempty"`
	// TeardownCleared is the last such hold once its kill or end finished, with when, kept so every later
	// state page tells the org (clearTeardown).
	TeardownCleared *runnerwire.TeardownHold `json:"teardown_cleared,omitempty"`
	// OutputCapture records that the create handed the sandbox an output
	// writer; a retirement that says the run had no output is refused when set.
	OutputCapture bool `json:"output_capture,omitempty"`
	// MachineKind is the kind the create was for (SandboxSpec.MachineKind, normalised: "" is a
	// container), so a later runnerd can tell a sandbox it cannot enumerate from one that is gone.
	MachineKind types.MachineKind `json:"machine_kind,omitempty"`
	// Tombstone marks a retired run the org acknowledged retiring, compacted to its identity
	// (compactRetired): only RunID, Ref, Lease.RunID and Retired remain.
	Tombstone bool `json:"tombstone,omitempty"`
	// OutputPending is the durable obligation to release a retired run's output: set with the
	// retirement receipt, cleared when a release succeeds, and kept through compaction, so a failed
	// release is retried at runner start and on every reconnect. The release still refuses
	// unsettled output.
	OutputPending bool `json:"output_pending,omitempty"`
	// LocalContain is a local operator's latch (wardyn-runnerd contain, contain.go): the proxy is stopped, every lease
	// is dropped and recover_containment is refused. Only the run's retirement clears it.
	LocalContain *runnerwire.LocalContain `json:"local_contain,omitempty"`
}

// restartReadyGrace is the least time a restart's provisional deadline leaves a run whose LapseBy passed
// while runnerd was down, for self-lapsing proxies (k8s) only; a Docker restart gives none. The org's READY
// re-lease may carry an ends_at extended during the outage or a renewal that raced the crash, and the run is
// lost if its proxy is stopped before that lease arrives.
const restartReadyGrace = 10 * time.Minute

// proxyExit is one ProxyExited obligation and the evidence that recorded it.
type proxyExit struct {
	Evidence string    `json:"evidence"`
	At       time.Time `json:"at"`
}
type localState struct {
	RunnerID uuid.UUID                   `json:"runner_id"`
	Revoked  bool                        `json:"revoked"`
	Runs     map[uuid.UUID]localRun      `json:"runs"`
	Actions  map[uuid.UUID]appliedAction `json:"actions"`
}
type appliedAction struct {
	Action runnerwire.PendingAction `json:"action"`
	Result runnerwire.ActionResult  `json:"result"`
}

const stateLimit = 64 << 20

func (m *Manager) load() error {
	f, err := m.root.Open("state.json")
	if errors.Is(err, os.ErrNotExist) {
		m.state = localState{RunnerID: m.runnerID, Runs: map[uuid.UUID]localRun{}, Actions: map[uuid.UUID]appliedAction{}}
		return m.save()
	}
	if err != nil {
		return err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return err
	}
	link, err := m.root.Lstat("state.json")
	if err != nil {
		return err
	}
	if !st.Mode().IsRegular() || st.Mode().Perm() != 0600 || link.Mode()&os.ModeSymlink != 0 || !os.SameFile(st, link) || st.Size() > stateLimit {
		return errors.New("unsafe runner lifecycle state")
	}
	dec := json.NewDecoder(io.LimitReader(f, stateLimit+1))
	// Unknown keys are ignored (from 0.9.3 on) so a state file a later runner wrote still loads after a
	// rollback. The size, mode, symlink, trailing-data and identity checks still refuse.
	if err := dec.Decode(&m.state); err != nil {
		return err
	}
	if err := dec.Decode(new(any)); !errors.Is(err, io.EOF) {
		return errors.New("trailing runner lifecycle state")
	}
	if m.state.RunnerID != m.runnerID || m.state.Runs == nil || m.state.Actions == nil {
		return errors.New("runner lifecycle identity mismatch")
	}
	for id, r := range m.state.Runs {
		if id == uuid.Nil || id != r.RunID || r.Lease.RunID != id || r.Ref != m.expectedRef(id) {
			return errors.New("runner lifecycle run mismatch")
		}
		if err := validateRetirementState(r); err != nil {
			return err
		}
		m.settleLoadedFailure(id, r)
	}
	return nil
}

// settleLoadedFailure drops a saved failure that a confirmed containment covers, and records one for an execution
// whose result an earlier runner lost.
func (m *Manager) settleLoadedFailure(id uuid.UUID, r localRun) {
	// An earlier runner recorded a repeated stop of a contained run as a failed change, though it had succeeded, and
	// a run that reports one is refused a new proxy. Cleared only when the confirmed containment already did what
	// that call would do; the containment itself stays, as does any other failure. What is dropped is logged.
	if f := r.MutationFailure; f != nil && f.Contained && r.Containment != nil && r.Containment.Contained &&
		containmentCovers(types.RunnerActionKind(r.Containment.Operation), f.Operation) && r.ProxyStoppedAt != nil && clearableFailure(r) == nil {
		slog.Info("runner dropped a contained run's saved stop failure", "run_id", id, "failure_id", f.ID, "operation", f.Operation)
		r.MutationFailure = nil
		m.state.Runs[id] = r
		m.dirty = true
	}
	if r.Retirement == nil && r.Generation != uuid.Nil && r.Executions[r.Generation] != "" && r.ExecID == "" {
		// A previous daemon may have executed before losing its durable result.
		// Fresh leases cannot authorize more work or discharge this uncertainty.
		if r.MutationFailure == nil {
			r.MutationFailure = &types.RunnerMutationFailure{ID: uuid.New(), Generation: r.Generation, Operation: r.Executions[r.Generation]}
			m.state.Runs[id] = r
			m.dirty = true
		}
	}
}

// ensureDurable is called under mu before publishing lifecycle facts or
// admitting governed work. Failed writes retain safety intent in memory.
func (m *Manager) ensureDurable() error {
	if !m.dirty {
		return nil
	}
	return m.save()
}

func (m *Manager) save() (err error) {
	m.dirty = true
	defer func() {
		if err == nil {
			m.dirty = false
		}
	}()

	b, err := json.Marshal(m.state)
	if err != nil {
		return err
	}
	if len(b) > stateLimit {
		return errors.New("runner lifecycle state capacity reached")
	}
	if err := m.root.Remove("state.tmp"); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	f, err := m.root.OpenFile("state.tmp", os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	_, writeErr := io.Copy(f, bytes.NewReader(b))
	syncErr := f.Sync()
	closeErr := f.Close()
	if err := errors.Join(writeErr, syncErr, closeErr); err != nil {
		return err
	}
	if err := m.root.Rename("state.tmp", "state.json"); err != nil {
		return err
	}
	dir, err := m.root.Open(".")
	if err != nil {
		return err
	}
	defer dir.Close()
	return dir.Sync()
}
