// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sync/atomic"
	"time"

	"github.com/cjohnstoniv/wardyn/internal/placement"
	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/runner/remote"
	"github.com/cjohnstoniv/wardyn/internal/runner/substrate"
	"github.com/cjohnstoniv/wardyn/internal/runnerwire"
	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
	"github.com/google/uuid"
)

// maxActionResultBytes bounds one action_result event body.
const maxActionResultBytes = runnerwire.MaxActionResultBytes

var errRunnerEventUnsupported = errors.New("runner event kind has no org ingestion")

// errRunnerIngestUnavailable is an organisation that cannot ingest runner events at all: a transient failure of
// its own, never a verdict on the event (DR-0436).
var errRunnerIngestUnavailable = errors.New("runner events: this organisation cannot ingest them (store or audit recorder not configured)")

// errRunnerUnknownRun is an event naming a run this organisation no longer has.
var errRunnerUnknownRun = errors.New("runner event names a run this organisation no longer has")

// substrateRegistry is the orchestrator's runtime registration seam.
type substrateRegistry interface {
	Add(substrate.Substrate)
	Remove(substrate.Substrate)
}

type runnerEndpoint struct {
	sub  *remote.Substrate
	link *remote.Link
}

// ownerSlots are one runner owner's LEASE-send slot and revive slot (capacity 1 each), both taken before a
// run's lock. They are the person's, not a runner's: runners that stop answering hold at most one lock
// connection for their owner's lease senders and one for their owner's revives, whatever number of runners
// that person claims and of their runs are re-leased or revived.
type ownerSlots struct {
	leasing, reviving chan struct{}
}

// runnerOwnerSlots is owner's slots. The owner of a run on a runner is the run's creator: placement
// (poolOwner, ownRunnerTargets) binds a run only to its creator's own claimed runners, which is what holds a
// task-less dispatch, a renewal and a proxy-only revive to the owner; BeginRunnerExecution re-checks it
// only for a run that execs or starts.
func (s *Server) runnerOwnerSlots(owner string) ownerSlots {
	s.runnerStreams.subsMu.Lock()
	defer s.runnerStreams.subsMu.Unlock()
	if o, ok := s.runnerStreams.owners[owner]; ok {
		return o
	}
	if s.runnerStreams.owners == nil {
		s.runnerStreams.owners = map[string]ownerSlots{}
	}
	o := ownerSlots{leasing: make(chan struct{}, 1), reviving: make(chan struct{}, 1)}
	s.runnerStreams.owners[owner] = o
	return o
}

// acquireLease takes the owner's LEASE-send slot, waiting at most wait (0: only if it is free now).
func (o ownerSlots) acquireLease(ctx context.Context, wait time.Duration) (release func(), ok bool) {
	return acquireSlot(ctx, o.leasing, wait)
}

// acquireRevive takes the owner's revive slot, waiting at most wait.
func (o ownerSlots) acquireRevive(ctx context.Context, wait time.Duration) (release func(), ok bool) {
	return acquireSlot(ctx, o.reviving, wait)
}

// acquireSlot takes a capacity-1 slot, waiting at most wait (0: only if it is free now).
func acquireSlot(ctx context.Context, slot chan struct{}, wait time.Duration) (release func(), ok bool) {
	release = func() { <-slot }
	select {
	case slot <- struct{}{}:
		return release, true
	default:
	}
	if wait <= 0 {
		return nil, false
	}
	t := time.NewTimer(wait)
	defer t.Stop()
	select {
	case slot <- struct{}{}:
		return release, true
	case <-t.C:
	case <-ctx.Done():
	}
	return nil, false
}

// runnerEndpoint is the one remote substrate (and Link) of a runner for this
// process, registered with the orchestrator so its refs route to it. Offline,
// its teardown verbs queue through the exact-binding pending-action store.
func (s *Server) runnerEndpoint(id uuid.UUID) runnerEndpoint {
	s.runnerStreams.subsMu.Lock()
	defer s.runnerStreams.subsMu.Unlock()
	if ep, ok := s.runnerStreams.subs[id]; ok {
		return ep
	}
	ep := runnerEndpoint{link: &remote.Link{}}
	opts := remote.Options{Queue: func(ctx context.Context, kind types.RunnerActionKind, ref string) error {
		return s.queueRunnerTeardown(ctx, id, kind, ref)
	}, Dispatch: s.runnersEnabled, Relay: s.acceptRelay, OutputAccepted: s.runnerOutputAccepted,
		MacOSVMDisks: func(ctx context.Context, reports []runner.MacOSVMDisk) { s.runnerMacOSVMDisks(ctx, id, reports) },
		ExecutionGeneration: func(ctx context.Context, method, ref string) (uuid.UUID, error) {
			return s.dispatchedGeneration(ctx, id, method, ref)
		}}
	if p := s.runnerPeering(); p != nil {
		ep.link.UsePeer(id, p.view, p.trans)
		// A runner's output open with no sink here goes to the run's launcher, and a launcher's sink yields to
		// the holder's adoption: the yield frees this process's tail first.
		opts.RunOutputLauncher, opts.OutputLease = p.outputLauncher, p.outputLease(id, ep.link)
		opts.OutputYielded, opts.OutputSinkCheck, opts.SinkCheckReads = s.fenceRunOutput, s.cfg.RunnerOutputSinkCheck, p.reads
	}
	ep.sub = remote.New(id.String(), ep.link, opts)
	if s.runnerStreams.subs == nil {
		s.runnerStreams.subs = map[uuid.UUID]runnerEndpoint{}
	}
	s.runnerStreams.subs[id] = ep
	if reg, ok := s.cfg.Runner.(substrateRegistry); ok {
		reg.Add(ep.sub)
	}
	return ep
}

// heldRunnerSessions is the runners whose session this replica holds, by the link a
// probe of their sandboxes goes over (remote.Link.Call answers offline otherwise).
func (s *Server) heldRunnerSessions() []uuid.UUID {
	s.runnerStreams.subsMu.Lock()
	defer s.runnerStreams.subsMu.Unlock()
	var held []uuid.UUID
	for id, ep := range s.runnerStreams.subs {
		if ep.link.HeldHere() {
			held = append(held, id)
		}
	}
	return held
}

// runnerOutputAccepted commits a runner run's accepted output end before the
// runner is told (remote.Options.OutputAccepted).
func (s *Server) runnerOutputAccepted(ctx context.Context, runID uuid.UUID, accepted int64) error {
	st, ok := s.cfg.Store.(store.PG)
	if !ok {
		return nil
	}
	return st.AdvanceRunnerOutputWatermark(ctx, runID, accepted)
}

func (s *Server) queueRunnerTeardown(ctx context.Context, runnerID uuid.UUID, kind types.RunnerActionKind, ref string) error {
	st, ok := s.cfg.Store.(store.PG)
	if !ok {
		return store.ErrRunnerActionRefused
	}
	a, queued, err := st.QueueRunnerTeardown(ctx, runnerID, kind, ref)
	if err == nil && queued {
		// The action waits for the runner; its receipt is runner.action.apply or runner.action.refuse.
		s.recordAudit(ctx, s.auditEvent(&a.RunID, types.ActorSystem, "wardynd", placement.ActionRunnerActionRequest,
			a.ID.String(), "success", mustJSON(map[string]any{"action": a.Kind, "runner_id": runnerID})))
		// The runner's session may be on another replica: end it there, so the fresh one reads the action.
		// Only for a new one: the lease sweep re-asserts a kept run's stop every pass, and ending the
		// session for an action already queued or answered would reset all its streams each time.
		s.announceRunnerGoaway(runnerID)
	}
	return err
}

// RegisterRunnerSubstrates registers every claimed runner at boot, before the
// boot reconcile, so a local run's ref routes to its runner (and an offline
// teardown queues) before that runner reconnects.
func (s *Server) RegisterRunnerSubstrates(ctx context.Context) error {
	st, ok := s.cfg.Store.(store.PG)
	if !ok {
		return nil
	}
	if s.cfg.RunnerPeer != nil {
		s.runnerHub(st) // its holder loop refreshes the view from boot, not from the first runner connection
	}
	runners, err := st.ListRunners(ctx)
	if err != nil {
		return err
	}
	for _, rn := range runners {
		if rn.State == types.RunnerClaimed {
			s.runnerEndpoint(rn.ID)
		}
	}
	return nil
}

// admitRunner is the production HubConfig.Admit: the durable inventory, queue,
// result and activity callbacks bound to the authenticated stored runner.
func (s *Server) admitRunner(_ context.Context, rn types.Runner) (remote.Admission, error) {
	if _, ok := s.cfg.Store.(store.PG); !ok || s.cfg.RunnerAuditPrepare == nil {
		return remote.Admission{}, errors.New("runner admission requires the Postgres store and the runner audit policy")
	}
	id := rn.ID
	ep := s.runnerEndpoint(id)
	var session atomic.Pointer[string] // this connection's fresh session id, once BeginInventory has run
	return remote.Admission{Substrate: ep.sub, Link: ep.link,
		Pending: func(ctx context.Context) ([]runnerwire.PendingAction, error) { return s.PendingFromRunner(ctx, id) },
		BeginInventory: func(ctx context.Context, sessionID string) error {
			session.Store(&sessionID)
			s.noteRunnerSession(id, sessionID)
			return s.BeginInventoryFromRunner(ctx, id, sessionID)
		},
		StatePage: func(ctx context.Context, session string, page runnerwire.StatePage) error {
			return s.StatePageFromRunner(ctx, id, session, page)
		},
		Event: func(ctx context.Context, ev runnerwire.Event) error {
			var sessionID string
			if p := session.Load(); p != nil {
				sessionID = *p
			}
			return s.eventFromRunner(ctx, id, sessionID, ev)
		},
		Activity: func(ctx context.Context, runID uuid.UUID) error { return s.ActivityFromRunner(ctx, id, runID) },
		Ready: func() {
			go s.releaseRunnerLeases(s.cfg.BaseCtx, id)
			s.startResidentErase(id)
			s.finalizeUndispatchedOnReady(id)
			peer := ep.link.ReadyPeer()
			sameSession := func() bool { return peer != nil && ep.link.ReadyPeer() == peer }
			go s.sweepRunnerOrphansOnReady(s.cfg.BaseCtx, id, ep.sub, sameSession, readySweepRetries)
			go s.releaseLegacyMacDrives(s.cfg.BaseCtx, id, ep.sub, sameSession)
			go s.pushRunnerWorkloadStatuses(s.cfg.BaseCtx, id)
			go s.resendMoveUnbound(s.cfg.BaseCtx, id)
		},
	}, nil
}

// BeginInventoryFromRunner is Admission.BeginInventory, off the read loop:
// when the previous session completed its inventory, an asserted subject's
// deferred action, and a run's deferred kill, each continue in one successor,
// then the new inventory begins.
// The successor is in this session's PENDING.
func (s *Server) BeginInventoryFromRunner(ctx context.Context, runnerID uuid.UUID, sessionID string) error {
	st, ok := s.cfg.Store.(store.PG)
	if !ok {
		return errRunnerIngestUnavailable
	}
	if _, err := st.ReissueDeferredAssertedRunnerActions(ctx, runnerID, sessionID); err != nil {
		return err
	}
	if _, err := st.ReissueDeferredRunKills(ctx, runnerID, sessionID); err != nil {
		return err
	}
	return st.BeginRunnerInventory(ctx, runnerID, sessionID)
}

// EventFromRunner is Admission.Event: the checked dispatcher of one runner's
// events. caps and waiting are the substrate's own; a kind with no org
// ingestion refuses rather than being acknowledged unrecorded.
func (s *Server) EventFromRunner(ctx context.Context, runnerID uuid.UUID, ev runnerwire.Event) error {
	return s.eventFromRunner(ctx, runnerID, "", ev)
}

// eventFromRunner is EventFromRunner for the connection whose fresh session is session ("" when it has
// none), so a caps event settles only that session's runner.connect row. Its error is classified: a refusal
// for good is recorded and becomes the EventRefusal the peer acknowledges (classifyRunnerEvent).
func (s *Server) eventFromRunner(ctx context.Context, runnerID uuid.UUID, session string, ev runnerwire.Event) error {
	var err error
	switch ev.Kind {
	case runnerwire.EventActionResult:
		err = s.ActionResultFromRunner(ctx, runnerID, ev)
	case runnerwire.EventAgentExit:
		err = s.ExitFromRunner(ctx, runnerID, ev)
	case runnerwire.EventSpool:
		err = s.DecisionIngestFromRunner(ctx, runnerID, ev)
	case runnerwire.EventPosture:
		err = s.PostureFromRunner(ctx, runnerID, remote.EventSession(ctx), ev)
	case runnerwire.EventDeviceCert:
		err = s.DeviceCertFromRunner(ctx, runnerID, remote.EventSession(ctx), ev)
	case runnerwire.EventResidentErase:
		err = s.ResidentEraseFromRunner(ctx, runnerID, ev)
	case runnerwire.EventWorkload:
		// The session the frame came in on, resumed ones included: session above is a fresh session's only.
		err = s.WorkloadFromRunner(ctx, runnerID, remote.EventSession(ctx), ev)
	case runnerwire.EventMacWindowUnexpected:
		err = s.MacWindowUnexpectedFromRunner(ctx, runnerID, ev)
	case runnerwire.EventCaps:
		s.capsFromRunner(ctx, runnerID, session, ev)
	case runnerwire.EventWaiting:
	default:
		err = fmt.Errorf("%w: %s", errRunnerEventUnsupported, ev.Kind)
	}
	return s.classifyRunnerEvent(ctx, runnerID, ev, err)
}

// PendingFromRunner is the PENDING source of a fresh session: one bounded page
// of the runner's oldest open actions. StatePageFromRunner refuses READY while
// an open action remains, so the next fresh session carries the next page.
func (s *Server) PendingFromRunner(ctx context.Context, runnerID uuid.UUID) ([]runnerwire.PendingAction, error) {
	st, ok := s.cfg.Store.(store.RunnerStore)
	if !ok {
		return nil, store.ErrRunnerActionRefused
	}
	page, _, err := st.ListPendingRunnerActions(ctx, runnerID)
	if err != nil {
		return nil, err
	}
	out := make([]runnerwire.PendingAction, 0, len(page))
	for _, a := range page {
		p := runnerwire.PendingAction{Retirement: a.Retirement, Quarantine: a.Quarantine, Recovery: a.Recovery,
			ID: a.ID, Kind: a.Kind, RunID: a.RunID, Ref: a.Ref}
		if a.NodeRecord != nil {
			p.NodeRecord = new(runner.NodeRecord)
			dec := json.NewDecoder(bytes.NewReader(a.NodeRecord))
			dec.DisallowUnknownFields()
			if err := dec.Decode(p.NodeRecord); err != nil {
				return nil, err
			}
		}
		out = append(out, p)
	}
	return out, nil
}

// ActionResultFromRunner is the checked action_result adapter. runnerID is
// the stream's authenticated stored identity; the store binds the event's run
// and the action to it in the committing transaction.
func (s *Server) ActionResultFromRunner(ctx context.Context, runnerID uuid.UUID, event runnerwire.Event) error {
	st, ok := s.cfg.Store.(store.RunnerStore)
	if !ok || s.cfg.RunnerAuditPrepare == nil {
		return errRunnerIngestUnavailable
	}
	if event.Kind != runnerwire.EventActionResult || event.RunID == nil || len(event.Data) > maxActionResultBytes {
		return errActionResultShape
	}
	var result runnerwire.ActionResult
	dec := json.NewDecoder(bytes.NewReader(event.Data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&result); err != nil {
		return errActionResultShape
	}
	if err := dec.Decode(new(any)); !errors.Is(err, io.EOF) {
		return errActionResultShape
	}
	_, _, err := st.RecordRunnerActionResult(ctx, runnerID, *event.RunID, result.ID, result.Outcome, result.Reason, result.ObservedAt, s.cfg.RunnerAuditPrepare)
	return err
}
