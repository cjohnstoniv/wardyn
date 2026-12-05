// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package offline

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/cjohnstoniv/wardyn/internal/retrylog"
	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/runnerspool"
	"github.com/cjohnstoniv/wardyn/internal/runnerwire"
	"github.com/cjohnstoniv/wardyn/internal/types"
	"github.com/google/uuid"
)

// Pending applies the org's durable queue in supplied order, before STATE and
// replay. A failed ACK retains the local result, so retry cannot repeat a
// destructive action against a later incarnation of the sandbox.
func (m *Manager) Pending(ctx context.Context, peer *runnerwire.Peer, actions []runnerwire.PendingAction) error {
	m.mu.Lock()
	m.retryRetiredReleases(ctx)
	m.mu.Unlock()
	m.retryUnconfirmedTeardowns(ctx)
	for _, a := range actions {
		result, err := m.apply(ctx, a)
		if err != nil {
			return err
		}
		b, err := json.Marshal(result)
		if err != nil {
			return err
		}
		if err := peer.EventAck(ctx, runnerwire.Event{Kind: runnerwire.EventActionResult, RunID: &a.RunID, Data: b}); err != nil {
			return err
		}
		if a.Kind == types.RunnerActionRetire && result.Outcome == "success" {
			// The org holds the receipt now. A failed compaction keeps the full record, as before.
			if err := m.compactRetired(a.RunID); err != nil {
				slog.WarnContext(ctx, "runner kept a retired run's full record", "run_id", a.RunID, "error", err)
			}
		}
	}
	return nil
}

// replayedAction answers an action already applied: done with its saved result, or an error when the
// org replays a different action under the same id. A retirement whose receipt was saved but whose
// output release never ran (a crash between the two) releases it on the org's replay. Release is
// idempotent and refuses unsettled output. m.mu is held.
func (m *Manager) replayedAction(ctx context.Context, a runnerwire.PendingAction) (runnerwire.ActionResult, bool, error) {
	old, ok := m.state.Actions[a.ID]
	if !ok {
		return runnerwire.ActionResult{}, false, nil
	}
	if !samePendingAction(old.Action, a) {
		return runnerwire.ActionResult{}, false, errors.New("pending action identity changed")
	}
	if old.Result.Outcome == "" {
		return runnerwire.ActionResult{}, false, nil
	}
	if a.Kind == types.RunnerActionRetire && old.Result.Outcome == "success" {
		m.releaseRetiredOutput(ctx, a.RunID)
	}
	return old.Result, true, m.save()
}

// acceptNodeRecord hands a security operator's node record to the substrate, an infrastructure fence
// it checks against its own record before it can complete containment (design K1 §3.1 (b)). It runs
// with m.mu unlocked; done means apply returns res and err now, and m.mu is then held again.
func (m *Manager) acceptNodeRecord(ctx context.Context, a runnerwire.PendingAction, local string) (res runnerwire.ActionResult, done bool, err error) {
	acc, ok := m.sub.(runner.NodeRecordAcceptor)
	if !ok {
		m.mu.Lock()
		res, err = m.refuseAction(ctx, a, errors.New("this runner's substrate takes no node record"))
		return res, true, err
	}
	if err = acc.AcceptNodeRecord(ctx, local, *a.NodeRecord); err != nil {
		m.mu.Lock()
		if errors.Is(err, runner.ErrNodeRecordRefused) {
			res, err = m.refuseAction(ctx, a, err)
			return res, true, err
		}
		return runnerwire.ActionResult{}, true, err
	}
	return runnerwire.ActionResult{}, false, nil
}

func (m *Manager) apply(ctx context.Context, a runnerwire.PendingAction) (runnerwire.ActionResult, error) {
	m.actionMu.Lock()
	defer m.actionMu.Unlock()
	proof := m.lostProof(ctx, a)
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.state.Revoked {
		return runnerwire.ActionResult{}, runnerwire.ErrRevoked
	}
	if err := m.ensureDurable(); err != nil {
		return runnerwire.ActionResult{}, err
	}
	if res, done, err := m.replayedAction(ctx, a); done || err != nil {
		return res, err
	}
	r, err := m.pendingRun(a, proof)
	if refused := (actionRefusal{}); errors.As(err, &refused) {
		return m.refuseAction(ctx, a, err)
	}
	if err != nil {
		return runnerwire.ActionResult{}, err
	}
	local := r.Ref
	if a.Kind == types.RunnerActionRetire {
		res, err := m.retireRun(ctx, a, r)
		if refused := (actionRefusal{}); errors.As(err, &refused) {
			return m.refuseAction(ctx, a, err)
		}
		return res, err
	}
	if a.Retirement != nil || r.Retired {
		// Refused, not failed: a plain error would fail Pending on every
		// fresh session and keep the runner from READY.
		return m.refuseAction(ctx, a, refusal(errors.New("unexpected retirement proof or retired identity")))
	}
	if a.Kind == types.RunnerActionQuarantine {
		return m.quarantineRun(ctx, a, r)
	}
	if a.Quarantine != nil {
		return runnerwire.ActionResult{}, errors.New("unexpected quarantine proof")
	}
	if r.ContainmentOnly && !missingIdentityAction(a) {
		// Refused for the same reason: a record kept only for containment never takes another action,
		// and an older control plane queued an end at every boot for a terminal run that kept its sandbox ref.
		return m.refuseAction(ctx, a, refusal(errors.New("containment-only identity refuses this action")))
	}
	if a.Kind == types.RunnerActionRecoverContainment {
		if r.LocalContain != nil {
			return m.refuseAction(ctx, a, refusal(errors.New("a local operator contained this run on its runner; only ending the run clears it")))
		}
		res, err := m.recoverContainment(a, r)
		if refused := (actionRefusal{}); errors.As(err, &refused) {
			// Refused, not failed: a plain error would fail Pending on every fresh session.
			return m.refuseAction(ctx, a, err)
		}
		return res, err
	}
	if a.Kind == types.RunnerActionRecoverMutation {
		return m.recoverMutation(a, r)
	}
	if a.Recovery != nil {
		return runnerwire.ActionResult{}, errors.New("unexpected mutation recovery proof")
	}
	ender, keeps := m.sub.(runner.SandboxEnder)
	if a.Kind == types.RunnerActionEnd && !keeps {
		// Refused, not failed, and before containment begins: a plain error would fail Pending on
		// every fresh session and keep the runner from READY. The org follows a refused end with a kill.
		return m.refuseAction(ctx, a, refusal(runner.ErrEndUnsupported))
	}
	if err := m.beginContainment(a, r); err != nil {
		return runnerwire.ActionResult{}, err
	}
	m.mu.Unlock()
	err = nil
	switch a.Kind {
	case types.RunnerActionKill:
		err = m.sub.KillSandbox(ctx, local)
	case types.RunnerActionStopProxy:
		if a.NodeRecord != nil {
			if res, done, err := m.acceptNodeRecord(ctx, a, local); done {
				return res, err
			}
		}
		err = m.stopper.StopProxy(ctx, local)
	case types.RunnerActionEnd:
		err = runner.KeptDespiteAWSCacheWipe(ctx, local, ender.EndSandbox(ctx, local))
	default:
		m.mu.Lock()
		return runnerwire.ActionResult{}, errors.New("unknown pending action")
	}
	m.mu.Lock()
	return m.settleApplied(ctx, a, err)
}

// settleApplied records what the substrate answered for a, with m.mu held: a containment-pending
// answer is held and refused, any other error fails, and a stop is stamped and saved as a receipt.
func (m *Manager) settleApplied(ctx context.Context, a runnerwire.PendingAction, err error) (runnerwire.ActionResult, error) {
	if pending := (*runner.ContainmentPendingError)(nil); errors.As(err, &pending) {
		// Held pending as the tick holds it, and refused rather than failed: a plain
		// error would fail Pending on every fresh session, so the runner would never
		// reach READY or send the state page that reports the hold.
		if perr := m.holdPendingLocked(a.RunID, pending); perr != nil {
			return runnerwire.ActionResult{}, perr
		}
		return m.refuseAction(ctx, a, err)
	}
	if unconfirmed := (*runner.TeardownUnconfirmedError)(nil); errors.As(err, &unconfirmed) {
		// Held and refused for the same reason: the run keeps its sandbox and what it holds, and the
		// runner reaches READY for its other runs.
		if herr := m.holdTeardownLocked(a.RunID, a.Kind); herr != nil {
			return runnerwire.ActionResult{}, herr
		}
		return m.refuseAction(ctx, a, err)
	}
	if err != nil {
		return runnerwire.ActionResult{}, err
	}
	r := m.state.Runs[a.RunID]
	at := m.now().UTC()
	outcome := "deferred"
	if m.settleFinishedLocked(a.RunID, &r, a.Kind, at) {
		outcome = "success"
	}
	m.state.Runs[a.RunID] = r
	result := runnerwire.ActionResult{ID: a.ID, Outcome: outcome, ObservedAt: at}
	m.state.Actions[a.ID] = appliedAction{Action: a, Result: result}
	if err := m.save(); err != nil {
		return runnerwire.ActionResult{}, err
	}
	return result, nil
}

// settleFinishedLocked stamps r, run id's record, for a kill, end or proxy stop (kind) that the substrate
// finished at at: the proxy is stopped, a pending report the tick held goes, a held kill or end is dropped,
// and the containment marker is stamped contained once no mutation of the run is in flight. It reports
// whether the marker is contained. m.mu is held.
func (m *Manager) settleFinishedLocked(id uuid.UUID, r *localRun, kind types.RunnerActionKind, at time.Time) bool {
	r.ProxyStoppedAt = &at
	// StopProxy returned nil only on completion evidence, so a pending report the tick held goes with it.
	r.ContainmentPending = nil
	if kind == types.RunnerActionKill || kind == types.RunnerActionEnd {
		r.clearTeardown(at) // this kill or end finished
	}
	contained := m.mutationsDrained(id) && (r.Containment.Contained || r.Containment.Operation == string(kind))
	if contained {
		marker := *r.Containment
		marker.Contained = true
		r.Containment = &marker
	}
	return contained
}

func (m *Manager) runIDs() []uuid.UUID {
	ids := make([]uuid.UUID, 0, len(m.state.Runs))
	for id := range m.state.Runs {
		ids = append(ids, id)
	}
	slices.SortFunc(ids, func(a, b uuid.UUID) int { return strings.Compare(a.String(), b.String()) })
	return ids
}

// errReplayHeld ends one run's spool replay when the run was quarantined or retired while it ran.
var errReplayHeld = errors.New("offline: the run was quarantined or retired during its spool replay")

// SetOrgSpoolVersion records the spool record version the organisation's AUTH_OK named on this connect (1 when it
// named none). Each replay sends a run's records up to it and holds the rest, with the run's exit, until a connect
// names a version that covers them.
func (m *Manager) SetOrgSpoolVersion(v int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.orgSpoolV = max(v, 1)
	m.heldLogged = nil // each connect logs each held run once
}

// SetOrgExitReason records whether the organisation's AUTH_OK named on this connect says it reads AgentExit.Reason.
// Every send of an exit takes the answer of the connection it goes out on, so a receipt stored with a reason that is
// replayed to an organisation that does not read one (an older one, or one rolled back to) goes without it.
func (m *Manager) SetOrgExitReason(reads bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.orgExitReason = reads
}

// exitForOrg is exit as the organisation this process last connected to can read it: its reason only when it said it
// reads one. The stored receipt is never changed.
func (m *Manager) exitForOrg(exit runnerwire.AgentExit) runnerwire.AgentExit {
	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.orgExitReason {
		exit.Reason = ""
	}
	return exit
}

// orgSpoolVersion is the organisation's spool record version as this process last heard it, never above this
// build's: 1 until the first connect.
func (m *Manager) orgSpoolVersion() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return min(max(m.orgSpoolV, 1), runnerspool.RecordVersion)
}

// noteHeld logs, once per connect, that run id's replay is held for a record newer than the organisation stores.
func (m *Manager) noteHeld(id uuid.UUID, orgV int) {
	m.mu.Lock()
	first := !m.heldLogged[id]
	if first {
		if m.heldLogged == nil {
			m.heldLogged = map[uuid.UUID]bool{}
		}
		m.heldLogged[id] = true
	}
	m.mu.Unlock()
	if first {
		slog.Warn("runnerd: holding a run's audit replay until the organisation stores its records", "run_id", id,
			"record_version", runnerspool.RecordVersion, "organisation_version", orgV)
	}
}

// Replay uses only the authenticated runner peer; expired run tokens are never
// involved. Spool ACKs and durable exit results survive reconnect and restart.
// It is the replay before READY: every run is tried.
func (m *Manager) Replay(ctx context.Context, peer *runnerwire.Peer) error {
	return m.replay(ctx, peer.EventsAck, false)
}

// replay sends each run's unacknowledged spool rows, then its exit. A run that fails is that run's
// own fault: the later runs are still sent, and its error is joined into the result, so this runner
// does not come ready with a spool it never replayed. paced is the periodic loop's pass: there a run
// that failed is not tried again until its own retrylog delay has passed, while the others go every
// pass. A failure, or a success, starts or clears that run's delay either way.
func (m *Manager) replay(ctx context.Context, send func(context.Context, []runnerwire.Event) error, paced bool) error {
	m.replayMu.Lock()
	defer m.replayMu.Unlock()
	m.mu.Lock()
	ids := m.runIDs()
	revoked := m.state.Revoked
	for id := range m.replayWaits {
		if _, ok := m.state.Runs[id]; !ok {
			delete(m.replayWaits, id)
		}
	}
	m.mu.Unlock()
	if revoked {
		return runnerwire.ErrRevoked
	}
	var errs []error
	for _, id := range ids {
		if err := ctx.Err(); err != nil {
			return errors.Join(append(errs, err)...)
		}
		m.mu.Lock()
		quarantined := m.state.Runs[id].Quarantine != nil || m.state.Runs[id].Retired
		now := m.now()
		wait, waiting := m.replayWaits[id]
		m.mu.Unlock()
		if quarantined || (paced && waiting && now.Before(wait.next)) {
			continue
		}
		err := m.replayRun(ctx, id, send)
		m.mu.Lock()
		if err != nil {
			wait.fails++
			wait.next = now.Add(retrylog.Delay(wait.fails))
			if m.replayWaits == nil {
				m.replayWaits = map[uuid.UUID]replayWait{}
			}
			m.replayWaits[id] = wait
		} else {
			delete(m.replayWaits, id)
		}
		m.mu.Unlock()
		if err != nil {
			errs = append(errs, fmt.Errorf("replay run %s: %w", id, err))
		}
	}
	return errors.Join(errs...)
}

// replayWait is a run whose replay failed: how many times in a row, and when it is next tried.
type replayWait struct {
	fails int
	next  time.Time
}

// replayRun sends one run's spool backlog and then its exit, unless it is quarantined or retired
// meanwhile.
func (m *Manager) replayRun(ctx context.Context, id uuid.UUID, send func(context.Context, []runnerwire.Event) error) error {
	spool, err := runnerspool.Open(filepath.Join(m.dir, "spools", id.String()), id)
	if err != nil {
		return fmt.Errorf("open the spool: %w", err)
	}
	orgV := m.orgSpoolVersion()
	err = spool.ReplayVersion(ctx, orgV, func(ctx context.Context, rows []runnerspool.Record) error {
		// A quarantine or retirement that lands mid-replay stops the rest of this run's backlog, as
		// one that landed before the replay began does.
		m.mu.Lock()
		held := m.state.Runs[id].Quarantine != nil || m.state.Runs[id].Retired
		m.mu.Unlock()
		if held {
			return errReplayHeld
		}
		evs := make([]runnerwire.Event, len(rows))
		for i, row := range rows {
			b, err := row.Marshal()
			if err != nil {
				return err
			}
			evs[i] = runnerwire.Event{Kind: runnerwire.EventSpool, RunID: &id, Data: b}
		}
		return send(ctx, evs)
	})
	closeErr := spool.Close()
	if errors.Is(err, runnerspool.ErrRecordAhead) {
		// The organisation does not store a record in the backlog yet: the run's exit, sent only after the whole
		// backlog, waits with it, and the runner still comes ready.
		m.noteHeld(id, orgV)
		return closeErr
	}
	if errors.Is(err, errReplayHeld) {
		// Held mid-replay: like a run held before it began, its exit is not sent either.
		return closeErr
	}
	if err := errors.Join(err, closeErr); err != nil {
		return err
	}
	m.mu.Lock()
	if err := m.ensureDurable(); err != nil {
		m.mu.Unlock()
		return err
	}
	r := m.state.Runs[id]
	m.mu.Unlock()
	if r.Exit == nil || r.ExitAcked {
		return nil
	}
	b, err := json.Marshal(m.exitForOrg(*r.Exit))
	if err != nil {
		return err
	}
	if err := send(ctx, []runnerwire.Event{{Kind: runnerwire.EventAgentExit, RunID: &id, Data: b}}); err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	current := m.state.Runs[id]
	if current.Exit != nil && *current.Exit == *r.Exit {
		current.ExitAcked = true
		m.state.Runs[id] = current
		return m.save()
	}
	return nil
}
