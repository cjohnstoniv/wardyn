// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

// Per-run lifecycle events (#1144): GET /api/v1/runs/{id}/events, a
// text/event-stream of the closed client.RunEvent vocabulary, fed by the state
// moves dispatch and the terminal paths already make (casRunState, the
// dispatcher's OnWaiting, the idle reaper's call into this package). The feed
// is an in-memory ring per run — resumable with Last-Event-ID within the
// daemon's lifetime, no table behind it. Each replica announces the events it
// emits to the others over NOTIFY (live_bus.go), so a reader on any replica
// follows a run another dispatches; a notice is a hint, and the keepalive
// re-read of the store ends a stream whose notice was lost. Event ids count
// within one replica's ring, so a Last-Event-ID is not portable across replicas.
package api

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"sync"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/audit"
	"github.com/cjohnstoniv/wardyn/internal/authz"
	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
	"github.com/cjohnstoniv/wardyn/pkg/client"
)

const (
	// runEventsBeat spaces the keepalive comment, which also keeps a proxy's
	// inter-read timeout (nginx proxy_read_timeout) from cutting an idle stream,
	// and the store re-read that ends a stream whose run ended on a path that
	// does not emit (a lease end, or a run that ended before a restart).
	runEventsBeat = 15 * time.Second
	// runEventsHold bounds one connection. Authentication runs once per
	// request, so a stream held forever would keep serving a session revoked
	// after it opened; closing it makes the client reconnect (Last-Event-ID)
	// through the middleware again.
	runEventsHold = 5 * time.Minute
	// runEventsRetention keeps an ended run's ring for a reconnecting reader.
	// After it, a reader gets the synthesized ended event alone.
	runEventsRetention = 10 * time.Minute
	// runEventsWrite bounds one batch's writes and flush. A peer that stops
	// reading, or an HTTP/2 peer that grants no flow-control window, blocks the
	// flush itself, where neither the hold nor the revocation check can end the
	// handler and free its stream slot.
	runEventsWrite = 30 * time.Second
	// maxRunEventStreams bounds one principal's concurrent streams (#1407).
	// Each is a goroutine, a held connection and a store read per beat, and a
	// portal serves every viewer of a person through that person's delegated
	// token, so without it one credential — or a reconnect loop gone wrong —
	// holds connections without bound. 32 leaves room for a person following
	// a wide fan-out of their own runs from a portal and the CLI at once. The
	// admin token is one principal: its callers share one 32.
	maxRunEventStreams = 32
)

// runEventHub holds every run's ring. Zero value is ready to use.
// ponytail: a run whose end reaches no emitter and no reader keeps its ring
// (a few small events) for the daemon's lifetime.
type runEventHub struct {
	mu    sync.Mutex
	rings map[uuid.UUID]*runEventRing
	// beat, hold and write override runEventsBeat, runEventsHold and
	// runEventsWrite for one server, so a test need not wait real seconds; zero
	// means the constant.
	beat, hold, write time.Duration
	// onBatch, when set, runs at the top of each batch of an issuer portal's stream, after its wake: tests only.
	onBatch func(*streamCut)
	// onSetup, when set, runs as an issuer portal's stream is set up, after its authorization: tests only.
	onSetup func()
	// streams counts each principal's open streams (maxRunEventStreams).
	streams map[runEventStreamer]int
	// publish, when set, sends the events this replica itself emits to the others
	// (live_bus.go). Events taken from another replica are appended with append, not emit.
	// It runs under mu, so the others hear a run's events in ring order: it must not block or
	// call the hub.
	publish func(runID uuid.UUID, evs []client.RunEvent)
}

// emit appends evs to runID's ring and tells the other replicas.
func (h *runEventHub) emit(runID uuid.UUID, evs ...client.RunEvent) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.emitLocked(runID, h.ringLocked(runID), evs...)
}

func (h *runEventHub) emitLocked(runID uuid.UUID, r *runEventRing, evs ...client.RunEvent) {
	h.appendLocked(runID, r, evs...)
	if h.publish != nil {
		h.publish(runID, evs)
	}
}

// runEventStreamer is who a stream counts against: the actor type with the
// name, so no principal string shares another kind of caller's slots.
type runEventStreamer struct {
	actor types.ActorType
	name  string
}

// openStream takes one of who's stream slots, returning its release and
// whether one was free.
func (h *runEventHub) openStream(who runEventStreamer) (func(), bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.streams[who] >= maxRunEventStreams {
		return nil, false
	}
	if h.streams == nil {
		h.streams = map[runEventStreamer]int{}
	}
	h.streams[who]++
	return func() {
		h.mu.Lock()
		defer h.mu.Unlock()
		if h.streams[who]--; h.streams[who] == 0 {
			delete(h.streams, who)
		}
	}, true
}

type runEventRing struct {
	events []client.RunEvent
	wake   chan struct{} // closed and replaced on every append
	// overAt is when settle first saw the run ended while its events from another replica could still come.
	overAt time.Time
	// followed: a reader had the stream open while the run was still going.
	followed bool
}

func (r *runEventRing) ended() bool {
	return len(r.events) > 0 && r.events[len(r.events)-1].Type == client.RunEventEnded
}

// ringLocked returns runID's ring, creating it. Caller holds h.mu.
func (h *runEventHub) ringLocked(runID uuid.UUID) *runEventRing {
	if h.rings == nil {
		h.rings = map[uuid.UUID]*runEventRing{}
	}
	r := h.rings[runID]
	if r == nil {
		r = &runEventRing{wake: make(chan struct{})}
		h.rings[runID] = r
	}
	return r
}

// append adds evs to runID's ring unless the ring has ended: once ended, a
// ring is closed, which is also what makes a KILLED->KILLED re-kill silent.
func (h *runEventHub) append(runID uuid.UUID, evs ...client.RunEvent) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.appendLocked(runID, h.ringLocked(runID), evs...)
}

func (h *runEventHub) appendLocked(runID uuid.UUID, r *runEventRing, evs ...client.RunEvent) {
	if r.ended() {
		return
	}
	now := time.Now().UTC()
	for _, ev := range evs {
		ev.ID = uint64(len(r.events)) + 1
		ev.At = now
		r.events = append(r.events, ev)
	}
	close(r.wake)
	r.wake = make(chan struct{})
	if r.ended() {
		time.AfterFunc(runEventsRetention, func() {
			h.mu.Lock()
			defer h.mu.Unlock()
			if h.rings[runID] == r {
				delete(h.rings, runID)
			}
		})
	}
}

// moved maps one won state CAS onto the vocabulary. casRunState is the one
// place every CAS is issued, so this is the one hook for all of them.
func (h *runEventHub) moved(runID uuid.UUID, from, to types.RunState) {
	switch {
	case from.IsTerminal():
		return
	case to == types.RunStarting:
		h.emit(runID, client.RunEvent{Type: client.RunEventProvisioning})
	case to == types.RunRunning && from == types.RunStarting:
		h.emit(runID, client.RunEvent{Type: client.RunEventReady})
	case to == types.RunFailed:
		h.emit(runID, client.RunEvent{Type: client.RunEventFailed, Reason: failedPhase(from)},
			client.RunEvent{Type: client.RunEventEnded, State: to})
	case to.IsTerminal():
		h.emit(runID, client.RunEvent{Type: client.RunEventEnded, State: to})
	}
}

// failedPhase is a FAILED event's machine reason: the state it failed from.
// The free-text failure hint is deliberately not it — it can carry a
// substrate's error text, and this feed carries no log content.
func failedPhase(from types.RunState) string {
	switch from {
	case types.RunQueued, types.RunPending:
		return client.RunFailedNotStarted
	case types.RunStarting:
		return client.RunFailedStartFailed
	default:
		return client.RunFailedRunFailed
	}
}

// idleStopped records the idle reaper's RUNNING->STOPPED win.
func (h *runEventHub) idleStopped(runID uuid.UUID) {
	h.emit(runID, client.RunEvent{Type: client.RunEventIdleStopped},
		client.RunEvent{Type: client.RunEventEnded, State: types.RunStopped})
}

// onWaiting wraps dispatch's OnWaiting so the first image pull the substrate
// reports becomes one pulling event; every other waiting reason is detail the
// status line already carries, not a lifecycle step.
func (h *runEventHub) onWaiting(runID uuid.UUID, next func(string)) func(string) {
	return func(detail string) {
		if statusDetailReason(detail) == "Pulling" {
			h.mu.Lock()
			r := h.ringLocked(runID)
			if len(r.events) > 0 && r.events[len(r.events)-1].Type == client.RunEventProvisioning {
				h.emitLocked(runID, r, client.RunEvent{Type: client.RunEventPulling})
			}
			h.mu.Unlock()
		}
		if next != nil {
			next(detail)
		}
	}
}

// settle ends a ring whose run the store already reports terminal. The store
// can say FAILED before the CAS's own emit lands (a reader opening in that
// window, or a keepalive re-read), and moved's failed+ended would then meet a
// closed ring — so settle writes the failed event itself, with the phase the
// ring's last event implies. An empty ring (a previous daemon's run) has no
// phase to infer, and gets ended alone. With a live bus, another replica may
// have moved the run and its events may still be on their way: a ring that has
// begun, or that a reader followed while the run was going (followed), waits
// half a beat for them. If they do not come, only a last event of
// ready tells the phase; any other leaves the reason out.
func (h *runEventHub) settle(runID uuid.UUID, state types.RunState) {
	h.mu.Lock()
	defer h.mu.Unlock()
	r := h.ringLocked(runID)
	shared := h.publish != nil
	if !state.IsTerminal() {
		r.followed = true
		return
	}
	if shared && (r.followed || len(r.events) > 0) && !r.ended() {
		if r.overAt.IsZero() {
			r.overAt = time.Now()
		}
		if time.Since(r.overAt) < cmp.Or(h.beat, runEventsBeat)/2 {
			return
		}
	}
	evs := []client.RunEvent{{Type: client.RunEventEnded, State: state}}
	if state == types.RunFailed && len(r.events) > 0 {
		reason := failedPhase(types.RunStarting)
		switch {
		case r.events[len(r.events)-1].Type == client.RunEventReady:
			reason = failedPhase(types.RunRunning)
		case shared:
			reason = ""
		}
		evs = append([]client.RunEvent{{Type: client.RunEventFailed, Reason: reason}}, evs...)
	}
	h.appendLocked(runID, r, evs...)
}

// since returns runID's events after id `after`, the id to read after next, the
// channel the next append closes, and whether the ring has ended. An `after`
// beyond the ring came from a previous daemon (or a pruned ring): ids only grow
// within one, so the whole ring is new to that reader. The caller keeps the
// returned id even when no event came with it: the old one would skip as many
// of this ring's first events.
func (h *runEventHub) since(runID uuid.UUID, after uint64) ([]client.RunEvent, uint64, <-chan struct{}, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	r := h.ringLocked(runID)
	if after > uint64(len(r.events)) {
		after = 0
	}
	evs := r.events[after:]
	if len(evs) == 0 && r.ended() {
		// A synthesized ring (a previous daemon's, or one rebuilt after pruning)
		// is shorter than the one the reader followed, so `after` can land on its
		// last id. Re-sending the terminal event is idempotent; sending nothing
		// leaves the reader reconnecting forever.
		evs = r.events[len(r.events)-1:]
	}
	return append([]client.RunEvent(nil), evs...), uint64(len(r.events)), r.wake, r.ended()
}

// handleRunEvents serves GET /api/v1/runs/{id}/events. Owner, admin or a service
// identity's sponsor (ownsRunOrSponsorOrAdmin): a caller who cannot read the run gets the same 404
// GET /runs/{id} answers. A portal's delegated token reads its person's runs
// (delegationAllowed). One principal holds at most maxRunEventStreams at a
// time; the next is refused 422 event_stream_cap. The stream ends after the
// ended event, after runEventsHold, or when the client or the daemon goes away.
func (s *Server) handleRunEvents(w http.ResponseWriter, r *http.Request) {
	id, ok := parseIDParam(w, r, "id", "run")
	if !ok {
		return
	}
	// An issuer portal's stream is bounded from admission: its opening reads are bounded, and its first
	// re-check is timed from here (runEventsIssuerCut).
	admitted, admittedAt := time.Now(), s.cfg.Now().UTC()
	ar, endOpening, issuer := s.runEventsOpening(r)
	run, ok := s.runEventsOpeningRun(w, ar, id, issuer)
	endOpening()
	if !ok {
		return
	}
	// After the read gate, so a non-reader gets the 404 and never a slot.
	actor, principal := actorFromRequest(r)
	release, ok := s.runEvents.openStream(runEventStreamer{actor, principal})
	if !ok {
		s.refuse(w, r, authz.Deny(authz.ReasonEventStreamCap, id.String(),
			fmt.Sprintf("too many open event streams (max %d) — close one and retry", maxRunEventStreams)).OnRun(id))
		return
	}
	defer release()
	// A malformed Last-Event-ID replays from the start rather than refusing:
	// it is a resume hint, and a full replay is never wrong.
	after, _ := strconv.ParseUint(r.Header.Get("Last-Event-ID"), 10, 64)
	openedAt := s.cfg.Now().UTC()
	ctx, w, cut, stop, refusal := s.runEventsIssuerCut(r, w, id, principal, admitted, admittedAt)
	defer stop()
	if refusal != nil {
		writeErrorReason(w, refusal.status, refusal.reason, refusal.msg) // with a refusal's headers, not the stream's
		return
	}
	rc := http.NewResponseController(w)
	deadline := rc.SetWriteDeadline
	if cut != nil {
		deadline = cut.SetWriteDeadline // refused once the stream is cut or ended: the batch stops
	}
	if err := deadline(time.Now().Add(cmp.Or(s.runEvents.write, runEventsWrite))); err != nil && cut != nil {
		return
	}
	if err := openEventStream(w, rc); err != nil {
		return
	}
	daemon := ctx
	if s.cfg.BaseCtx != nil {
		daemon = s.cfg.BaseCtx
	}
	hold := time.NewTimer(cmp.Or(s.runEvents.hold, runEventsHold))
	defer hold.Stop()
	beat := time.NewTicker(cmp.Or(s.runEvents.beat, runEventsBeat))
	defer beat.Stop()

	s.runEvents.settle(id, run.State)
	for {
		evs, next, wake, ended := s.runEvents.since(id, after)
		after = next
		if cut != nil && s.runEvents.onBatch != nil {
			s.runEvents.onBatch(cut)
		}
		// The server sets no write deadline (boot_serve.go), so each batch sets
		// its own (runEventsWrite) and clears it before the wait: an HTTP/2
		// deadline resets the stream even while nothing is being written.
		if err := deadline(time.Now().Add(cmp.Or(s.runEvents.write, runEventsWrite))); err != nil && cut != nil {
			return
		}
		for _, ev := range evs {
			data, _ := json.Marshal(ev)
			if _, err := fmt.Fprintf(w, "id: %d\nevent: %s\ndata: %s\n\n", ev.ID, ev.Type, data); err != nil {
				return
			}
		}
		if err := rc.Flush(); err != nil || ended {
			return
		}
		if err := deadline(time.Time{}); err != nil && cut != nil {
			return
		}
		select {
		case <-wake:
		case <-beat.C:
			if _, err := fmt.Fprint(w, ": keepalive\n\n"); err != nil {
				return
			}
			// An issuer portal's stream is checked beside it, by its cut's watch (runEventsIssuerCut).
			if s.eventsReaderGone(r, cut, principal, openedAt) {
				return
			}
			if cur, err := s.cfg.Store.GetRun(ctx, id); err == nil {
				s.runEvents.settle(id, cur.State)
			}
		case <-hold.C:
			return
		case <-ctx.Done():
			return
		case <-daemon.Done():
			return
		}
	}
}

// eventsReaderGone reports whether a stream's reader lost access since openedAt: the API token that admitted it, on
// every stream, and for a non-issuer stream the session and delegation checks. An issuer portal's stream (cut != nil)
// has those checked beside it, by its cut's watch.
func (s *Server) eventsReaderGone(r *http.Request, cut *streamCut, principal string, openedAt time.Time) bool {
	return s.admittedTokenGone(r.Context()) ||
		cut == nil && (s.sessionRevokedSince(r, principal, openedAt) || s.delegationEndedSince(r))
}

// admittedTokenGone reports whether the API token that admitted a stream, a person's or a service identity's, can no
// longer authenticate: revoked, expired, or a CLI sign-in's token whose session ended, read fresh by its id. It is
// asked apart from the principal's revocation cut, because revoking one token writes only that token's row. A store
// that cannot say ends the stream too, and the reconnect re-authenticates. A stream no API token admitted has
// nothing to check here. The lifecycle stream asks it at each keepalive, the output stream before each release.
func (s *Server) admittedTokenGone(ctx context.Context) bool {
	id := apiTokenIDFromContext(ctx)
	if id == uuid.Nil {
		return false
	}
	tr, ok := s.cfg.Store.(store.LiveAPITokenReader)
	if !ok {
		return true
	}
	_, err := tr.GetLiveAPIToken(ctx, id)
	return err != nil
}

// sessionRevokedSince reports whether the caller's session was revoked after
// openedAt. Authentication ran once, when the stream opened; this cuts a
// revoked session off at the next keepalive instead of at the hold. An
// unanswerable check ends the stream too — the reconnect re-authenticates.
// The admin token is not a session, so nothing revokes it here. A service
// identity's stream ends when the identity is suspended or retired, its sponsor
// changed after the stream opened, or its sponsor's session is no longer live.
func (s *Server) sessionRevokedSince(r *http.Request, principal string, openedAt time.Time) bool {
	if name, sponsor, isService := serviceIdentityFromContext(r.Context()); isService {
		return s.serviceEndedSince(r, name, sponsor, openedAt)
	}
	if s.cfg.SessionRevocations == nil {
		return false
	}
	// The admin token authenticated as the system with no device behind it; a
	// device keeps the check (a revoke-all still ends its stream). Not a service
	// identity, whose actor can read as the system under D8's fallback form and
	// returned above.
	if actorType, _ := actorFromRequest(r); actorType == types.ActorSystem {
		if _, isDevice := deviceFromContext(r.Context()); !isDevice {
			return false
		}
	}
	// A stream an API token or a delegated token admitted is checked as that token is (epoch -1): a
	// revoke or a deactivated identity ends it, a browser-only cut (sign-out) does not.
	revoked, err := s.admittedRevoked(r.Context(), principal, openedAt)
	return err != nil || revoked
}

// delegationEndedSince reports whether a delegated stream's token is no longer
// live: its ten-minute TTL passed or its portal was revoked since the stream
// opened. It asks the store the question delegatedTokenAuth asked at open
// (GetDelegatedTokenByRaw: unexpired and portal not revoked), and anything but
// a live answer ends the stream — a lookup failure and a store without the
// portal capability included — so the reconnect re-authenticates. A request
// that is not delegated has nothing to check.
func (s *Server) delegationEndedSince(r *http.Request) bool {
	if _, delegated := audit.DelegationFrom(r.Context()); !delegated {
		return false
	}
	ds, ok := s.cfg.Store.(store.DelegateStore)
	if !ok {
		return true
	}
	tok, ok := bearerToken(r)
	if !ok {
		return true
	}
	_, err := ds.GetDelegatedTokenByRaw(r.Context(), tok, s.cfg.Now().UTC())
	return err != nil
}

type runEventsOpeningKey struct{}

// issuerBoundedStreams are the stream routes whose opening reads share one bound from the bearer read on.
var issuerBoundedStreams = map[string]bool{
	"GET /api/v1/runs/{id}/events":        true,
	"GET /api/v1/runs/{id}/output/stream": true,
}

// runEventsOpeningStart starts the event stream's opening bound before its bearer is read: on a stream route
// (issuerBoundedStreams) it returns ctx bounded by issuerAdmitBound and the bound's end, which the admitted request carries
// (withRunEventsOpening) so the opening's later reads share the one deadline. Any other route gets ctx back,
// unbounded, and a zero end.
func runEventsOpeningStart(r *http.Request) (context.Context, time.Time, context.CancelFunc) {
	if rctx := chi.RouteContext(r.Context()); rctx == nil || !issuerBoundedStreams[r.Method+" "+rctx.RoutePattern()] {
		return r.Context(), time.Time{}, func() {}
	}
	end := time.Now().Add(issuerAdmitBound())
	ctx, cancel := context.WithDeadline(r.Context(), end)
	return ctx, end, cancel
}

// withRunEventsOpening carries the opening bound's end on ctx; a zero end carries nothing.
func withRunEventsOpening(ctx context.Context, end time.Time) context.Context {
	if end.IsZero() {
		return ctx
	}
	return context.WithValue(ctx, runEventsOpeningKey{}, end)
}

// runEventsOpening is r with its authorization reads bounded by supportWatchWait for an issuer portal's
// stream, and r as it is for any other; the func ends the bound. The bound starts at the bearer read when the
// delegated lane started it (runEventsOpeningStart), and here otherwise.
func (s *Server) runEventsOpening(r *http.Request) (*http.Request, func(), bool) {
	via, delegated := audit.DelegationFrom(r.Context())
	if _, principal := actorFromRequest(r); !delegated || !issuerPortalPerson(&via, principal) {
		return r, func() {}, false
	}
	ctx, cancel := context.WithTimeout(r.Context(), issuerAdmitBound())
	if end, ok := r.Context().Value(runEventsOpeningKey{}).(time.Time); ok {
		cancel()
		ctx, cancel = context.WithDeadline(r.Context(), end) // the bound began before the bearer was read
	}
	return r.WithContext(ctx), cancel, true
}

// runEventsOpeningRun is the read gate (getRunForAccess) of an event stream's opening. An issuer portal's
// stream reads its run itself, under the opening's bound: a run that does not exist is the read gate's own 404,
// and a read that fails or runs out the retryable 503, never a 500.
func (s *Server) runEventsOpeningRun(w http.ResponseWriter, r *http.Request, id uuid.UUID, issuer bool) (types.AgentRun, bool) {
	if !issuer {
		return s.getRunForAccess(w, r, id, s.ownsRunOrSponsorOrAdmin)
	}
	run, gone, ok := s.issuerOpeningRun(r.Context(), w, id, runEventsUnverifiableMsg)
	if gone {
		writeErrorReason(w, http.StatusNotFound, reasonRunNotFound, "run not found") // as getRunUnchecked answers
	}
	if !ok || !s.authorizeLoadedRun(w, r, run, s.ownsRunOrSponsorOrAdmin) {
		return types.AgentRun{}, false
	}
	return run, true
}

// runEventsIssuerCut is the guarded cut over an issuer portal's event stream, and ctx, w and a no-op stop for
// any other request. The stream ends at its grant's end, and its authority runs beside it, every beat from
// admitted, each lookup bounded by supportWatchWait: the grant (its portal's revoke included), the person's
// session cutoff since admittedAt, the person's identity and the portal's pin on the current tree. A check that
// fails cuts the stream, a blocked write included, so it ends within one beat and the bound of the event
// (20 s). A setup that took a beat or longer is checked afresh before any event goes, and a refusal of that
// check, or of the grant's read, is returned to be answered instead of the stream.
func (s *Server) runEventsIssuerCut(r *http.Request, w http.ResponseWriter, runID uuid.UUID, principal string, admitted, admittedAt time.Time) (context.Context, http.ResponseWriter, *streamCut, func(), *uiDialError) {
	via, delegated := audit.DelegationFrom(r.Context())
	if !delegated || !issuerPortalPerson(&via, principal) {
		return r.Context(), w, nil, func() {}, nil
	}
	if s.runEvents.onSetup != nil {
		s.runEvents.onSetup()
	}
	every := cmp.Or(s.runEvents.beat, runEventsBeat)
	bound := time.Duration(cmp.Or(supportWatchWaitNS.Load(), int64(supportWatchWait)))
	check := func(lctx context.Context) error {
		return s.runEventsIssuerHolds(lctx, principal, via, runID, admittedAt)
	}
	none := func() {}
	lctx, lcancel := context.WithTimeout(r.Context(), bound)
	end, v := s.delegationLive(lctx, via)
	var err error
	if v == verdictOK && time.Since(admitted) >= every {
		err = check(lctx)
	}
	lcancel()
	switch {
	case errors.Is(err, errRunEventsRunGone): // the run went during setup: the read gate's own 404
		return r.Context(), w, nil, none, &uiDialError{status: http.StatusNotFound, reason: reasonRunNotFound, msg: "run not found"}
	case v.unavailable() || (err != nil && !errors.Is(err, errRunEventsAuthorityEnded)):
		return r.Context(), w, nil, none, &uiDialError{status: http.StatusServiceUnavailable, reason: uiDeniedReasonRevocationUnavailable, msg: runEventsUnverifiableMsg}
	case v != verdictOK || err != nil:
		return r.Context(), w, nil, none, &uiDialError{status: http.StatusForbidden, reason: uiDeniedReasonRevoked, msg: runEventsNoLongerAuthorizedMsg}
	}
	ctx, cancel := context.WithCancel(r.Context())
	cut := newStreamCut(w, time.Now().Add(end.Sub(s.cfg.Now())), cancel)
	cut.watch(ctx, admitted.Add(every), every, bound, nil, check)
	return ctx, cut.Writer(w), cut, func() {
		defer cancel()
		cut.End()
	}, nil
}

// The answers to an issuer portal's stream whose setup check refused or could not be made.
const (
	runEventsNoLongerAuthorizedMsg = "This event stream is no longer authorized; open it again"
	runEventsUnverifiableMsg       = "Could not verify this event stream; try again"
)

// The answers of an issuer portal's event-stream check that are not a pass: its authority refused, a lookup
// that could not answer, and the run no longer there. An open stream ends on any of them; an opening answers
// 403, 503 and 404 for them.
var (
	errRunEventsAuthorityEnded = errors.New("api: this event stream is no longer authorized")
	errRunEventsUnverifiable   = errors.New("api: this event stream's authority could not be read")
	errRunEventsRunGone        = errors.New("api: this event stream's run no longer exists")
)

// runEventsIssuerHolds is one tick of an issuer portal's event stream: the person's session cutoff as the
// keepalive reads it, the grant in portal_grants, and the person's identity and the portal's pin over the run
// read fresh. Anything but a live answer ends the stream; the reconnect re-authenticates.
func (s *Server) runEventsIssuerHolds(ctx context.Context, principal string, via types.DelegationVia, runID uuid.UUID, openedAt time.Time) error {
	if s.cfg.SessionRevocations != nil {
		revoked, err := s.admittedRevoked(ctx, principal, openedAt)
		if err != nil {
			return errRunEventsUnverifiable
		}
		if revoked {
			return errRunEventsAuthorityEnded
		}
	}
	if _, v := s.delegationLive(ctx, via); v.unavailable() {
		return errRunEventsUnverifiable
	} else if v != verdictOK {
		return errRunEventsAuthorityEnded
	}
	run, err := s.cfg.Store.GetRun(ctx, runID)
	if errors.Is(err, store.ErrNotFound) {
		return errRunEventsRunGone
	}
	if err != nil {
		return errRunEventsUnverifiable
	}
	if de := s.issuerPortalPersonHolds(ctx, principal, via, run); de != nil {
		if de.status == http.StatusServiceUnavailable {
			return errRunEventsUnverifiable
		}
		return errRunEventsAuthorityEnded
	}
	return nil
}
