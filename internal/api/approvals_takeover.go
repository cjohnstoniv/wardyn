// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

// "Needs you" (#2963): the run's agent asks a person to take over its desktop or terminal (`wardyn needs-you
// <reason>`, raised as a human_takeover approval through the proxy). A person takes over, drives what the agent
// already has, and hands back in one click. The request is never approved or denied: its three verbs are here, behind
// the same entry rule as an attach ticket (admitRunEntry), because taking over IS interactive entry.
//
// Nothing here lets the run reach more. No credential is stored, brokered or handed to the agent; the person types
// into the run's own desktop or terminal, and what they type is never recorded as input: the boot seed's cast is
// output only (wardyn-rec runs asciinema without --stdin), so is the console terminal's session cast, the desktop
// relay records the sandbox's side only, and every row below carries a closed set of keys. What the terminal shows,
// echoed characters included, is output a recorded run keeps: recording.pause marks the gap, but no terminal recorder
// acts on recording_gap yet. A recorded desktop keeps no screen frames from take over to hand back
// (PauseDesktopRecording) on the replica that takes over, and a hand back on another replica ends it on the live bus.
package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/approval"
	"github.com/cjohnstoniv/wardyn/internal/authz"
	"github.com/cjohnstoniv/wardyn/internal/db"
	"github.com/cjohnstoniv/wardyn/internal/livebus"
	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// approvalTakeover is the optional ApprovalService surface behind take over and hand back.
type approvalTakeover interface {
	TakeOver(ctx context.Context, id uuid.UUID, holder string) (types.ApprovalRequest, string, error)
	HandBack(ctx context.Context, id uuid.UUID, holder string, at time.Time) (types.ApprovalRequest, error)
}

// takeoverNotDecidableBody answers approve/deny on a human_takeover row, for every tier.
const takeoverNotDecidableBody = "A takeover request is answered by taking over or declining, not by approve or deny"

// recordingGapReason is the reason the pause and resume rows give for the gap.
const recordingGapReason = "takeover"

// takeoverScopeOf checks a raised human_takeover scope and returns its canonical form: exactly one
// key, a non-empty reason within the cap the proxy clamps to (plus its truncation marker).
func takeoverScopeOf(raw json.RawMessage) (json.RawMessage, bool) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	var sc types.TakeoverScope
	if dec.Decode(&sc) != nil {
		return nil, false
	}
	sc.Reason = strings.TrimSpace(sc.Reason)
	if sc.Reason == "" || len(sc.Reason) > types.MaxTakeoverReason+len("… (truncated)") {
		return nil, false
	}
	out, err := json.Marshal(sc)
	return out, err == nil
}

// refuseBackgroundTakeoverRaise answers a raise from a Background run with the 409 the takeover verbs
// give it (run_background_only): nobody can take over a run with no terminal or desktop, so no request
// is stored and no banner asks for one, and `wardyn needs-you` prints the refusal and returns at once
// rather than waiting for a person who cannot come. True when it has answered.
func (s *Server) refuseBackgroundTakeoverRaise(w http.ResponseWriter, r *http.Request, runID uuid.UUID) bool {
	run, err := s.cfg.Store.GetRun(r.Context(), runID)
	if err != nil {
		writeServerError(w, r, "load run for human_takeover", err)
		return true
	}
	return s.refuseBackgroundOnly(w, r, run, "terminal")
}

// takeoverReason is a human_takeover row's reason ("" when the scope does not parse).
func takeoverReason(ap types.ApprovalRequest) string {
	var sc types.TakeoverScope
	_ = json.Unmarshal(ap.RequestedScope, &sc)
	return sc.Reason
}

// auditTakeoverRequest writes takeover.request: the agent asked for a person.
func (s *Server) auditTakeoverRequest(ctx context.Context, agent string, ap types.ApprovalRequest) {
	s.recordAudit(ctx, s.auditEvent(&ap.RunID, types.ActorAgent, agent, "takeover.request", ap.ID.String(), "success",
		mustJSON(map[string]any{"approval_id": ap.ID, "reason": takeoverReason(ap)})))
}

// loadTakeover is the shared front of the three verbs: the approval, then the run's entry rule,
// then the kind. The entry rule runs before the kind so a caller who may not enter the run learns
// nothing about the row; one who may is told plainly that the row is not a takeover request.
func (s *Server) loadTakeover(w http.ResponseWriter, r *http.Request) (types.ApprovalRequest, types.AgentRun, bool) {
	authorizedAt := s.cfg.Now().UTC()
	id, ok := parseIDParam(w, r, "id", "approval")
	if !ok {
		return types.ApprovalRequest{}, types.AgentRun{}, false
	}
	ap, err := s.cfg.Approvals.Get(r.Context(), id)
	if notFoundIf(w, err, "approval", reasonApprovalNotFound) {
		return ap, types.AgentRun{}, false
	}
	if err != nil {
		writeServerError(w, r, "get approval", err)
		return ap, types.AgentRun{}, false
	}
	// Someone who may not enter the run gets the 404 a missing request gets, not the run's own
	// (no oracle on the approval id), audited as a foreign entry. admitRunEntry writes the rest: a
	// super admin's 403 (they see every run), and a sponsor's refusal by capability. operator is the
	// run-reach tier, asked once: the entry rule below asks it again, and its answer is the same.
	operator := s.isOperator(r.Context())
	if run, err := s.cfg.Store.GetRun(r.Context(), ap.RunID); err == nil &&
		!operator && !mayEnterRun(run, principalFromRequest(r), false) && !s.sponsorsRun(r, run) {
		s.refuse(w, r, authz.Deny(authz.ReasonAttachTicketForeignRun, run.ID.String(), "approval not found").
			OnRun(run.ID).AsIf(authz.Reason(reasonApprovalNotFound)))
		return ap, types.AgentRun{}, false
	}
	run, asSponsor, ok := s.admitRunEntry(w, r, ap.RunID, authorizedAt, "")
	if !ok {
		return ap, run, false
	}
	if ap.Kind != types.ApprovalHumanTakeover {
		writeErrorReason(w, http.StatusConflict, reasonNotATakeoverRequest, "this approval is not a takeover request")
		return ap, run, false
	}
	// The run profile's deny_interactive door, as on the attach WebSocket: a super admin's entry is
	// exempt where the admin door is, a sponsor's never.
	if (!operator || asSponsor || !s.adminDoorExempt(run)) && s.refuseInteractiveAttach(w, r, run) {
		return ap, run, false
	}
	return ap, run, true
}

// loadHandBack is loadTakeover for a hand back, except that the person holding the take over releases it without
// meeting the entry rule again: a hand back grants no entry, and a holder whose entry was withdrawn must still be
// able to give control back so the agent and the recording resume. Every other caller meets loadTakeover
// unchanged, so one who may not enter the run still gets the 404 a missing request gets.
func (s *Server) loadHandBack(w http.ResponseWriter, r *http.Request) (types.ApprovalRequest, types.AgentRun, bool) {
	id, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		return s.loadTakeover(w, r)
	}
	_, principal := actorFromRequest(r)
	ap, err := s.cfg.Approvals.Get(r.Context(), id)
	if err != nil || principal == "" || ap.Kind != types.ApprovalHumanTakeover || ap.State != types.ApprovalApproved ||
		ap.HandedBackAt != nil || ap.TakeoverHolder != principal {
		return s.loadTakeover(w, r)
	}
	run, err := s.cfg.Store.GetRun(r.Context(), ap.RunID)
	if err != nil {
		writeServerError(w, r, "get run", err)
		return ap, run, false
	}
	return ap, run, true
}

// takeoverResponse is a take over / hand back answer: the row, and where the person drives.
type takeoverResponse struct {
	types.ApprovalRequest
	// Surface is "desktop" when the run declares a desktop UI app (types.UIApp.IsDesktop) the gateway lets the person in to (the
	// app named novnc always, any other only while the run's data_out rule is allowed), or is a VM run whose built-in desktop the
	// browser can drive (the UI gateway on), else "terminal".
	Surface string `json:"surface"`
	// App is the UI app the desktop surface means: the declared desktop app, or the gateway's built-in desktop on a VM run.
	// Empty for the terminal.
	App string `json:"app,omitempty"`
}

// takeoverSurface is where a takeover of run puts the person: its declared desktop, or a desktop VM
// run's built-in desktop (the gateway's __desktop app) while the browser can drive it, else its terminal.
// A run whose desktop is view only in the browser (desktopViewOnly: a macOS VM the Mac keeps view only, or a run
// while a window onto it is open on the person's own computer) keeps the terminal, as does one whose agent
// allows no desktop sign-ins (the door the desktop would open is refused), as does a run whose governance
// profile denies UI apps, as does a desktop app declared under a name other than novnc while the run's data_out
// rule is not allowed (or cannot be read). The second value names the UI app a desktop surface enters (the app named
// novnc before any other declared desktop, else the built-in desktop of a VM run), and is empty for the terminal.
func (s *Server) takeoverSurface(ctx context.Context, run types.AgentRun) (surface, app string) {
	if !s.uiGatewayEnabled() {
		return "terminal", ""
	}
	// The desktop door refuses a run under deny_ui_apps; an unreadable profile gets the terminal, which that limit does not refuse.
	if p, err := s.runUnit(ctx, run); err != nil || (p != nil && p.Limits.DenyUIApps) {
		return "terminal", ""
	}
	if apps, err := s.effectiveUIApps(ctx, run.ID); err == nil {
		var other string
		for _, a := range apps {
			if !a.IsDesktop() {
				continue
			}
			if a.Name == types.UIAppDesktopName {
				return "desktop", a.Name
			}
			if other == "" {
				other = a.Name
			}
		}
		// The gateway refuses a desktop app declared under another name when the run's data_out rule is not allowed
		// (refuseAppDataOut exempts only the name novnc), so the rule is read only for such an app, and an unreadable
		// or stricter rule keeps the terminal for it.
		if other != "" {
			if rule, _, rerr := s.runDataOutRule(ctx, run.ID); rerr == nil && rule == types.TransferAllowed {
				return "desktop", other
			}
		}
	}
	if run.MachineKind.IsVM() && !run.BackgroundOnly() && !s.desktopViewOnly(ctx, run) && !s.macOSDesktopSignInsOff(ctx, run) {
		return "desktop", uiDesktopAppName
	}
	return "terminal", ""
}

// projectTakeoverSurface sets Surface and App on every take over row someone still holds (APPROVED, not handed
// back), from the same takeoverSurface the take over answered with, so a page that reloads while the person holds
// control enters what the server chose and not a guess. The run is read once per run id; a run that cannot be read
// leaves the row's two fields empty, and the console then falls back to its own reading of the run.
func (s *Server) projectTakeoverSurface(ctx context.Context, rows []types.ApprovalRequest) {
	runs := map[uuid.UUID]*types.AgentRun{}
	type served struct{ surface, app string }
	answers := map[uuid.UUID]served{}
	for i := range rows {
		ap := rows[i]
		if ap.Kind != types.ApprovalHumanTakeover || ap.State != types.ApprovalApproved || ap.HandedBackAt != nil {
			continue
		}
		// An ended run's take-over stays approved with no hand-back; there is nothing left to enter.
		run := s.projectedRun(ctx, runs, ap.RunID)
		if run == nil || run.State.IsTerminal() {
			continue
		}
		a, ok := answers[ap.RunID]
		if !ok {
			a.surface, a.app = s.takeoverSurface(ctx, *run)
			answers[ap.RunID] = a
		}
		rows[i].Surface, rows[i].App = a.surface, a.app
	}
}

// takeoverRecorded reports whether run is being recorded, so a takeover's gap is marked.
func (s *Server) takeoverRecorded(run types.AgentRun) bool {
	return s.cfg.RecordingStore != nil && !runIsUnrecordable(run)
}

// recordingGap writes recording.pause or recording.resume (the gap's start or end, with its reason,
// in the tamper-evident log) and tells every replica's recorder over the live bus. Only a desktop's
// recorder consumes the notice (onRecordingGapNotice: a resume ends the take over's desktop hold on
// the replica that holds it), so a terminal's output in the gap is still recorded.
func (s *Server) recordingGap(ctx context.Context, ap types.ApprovalRequest, paused bool, data map[string]any) {
	action := "recording.resume"
	if paused {
		action = "recording.pause"
	}
	data["approval_id"], data["reason"] = ap.ID, recordingGapReason
	s.recordAudit(ctx, s.auditEvent(&ap.RunID, types.ActorSystem, "wardyn", action, ap.RunID.String(), "success", mustJSON(data)))
	s.noticeRecordingGap(ap, paused)
}

// noticeRecordingGap is recordingGap's live-bus half, with no audit row: a repeated notice changes nothing.
func (s *Server) noticeRecordingGap(ap types.ApprovalRequest, paused bool) {
	s.publishNotice(livebus.KindRecordingGap, ap.RunID, recordingGapNotice{ApprovalID: ap.ID, Paused: paused, Reason: recordingGapReason,
		DesktopHold: takeoverHold(ap.ID)})
}

// takeoverHold is a take over's hold on its run's desktop recording. The replica that answered the take
// over takes it, and so does every recorded desktop stream that reads the take over open
// (vmSignInWatch.sync), under the same id: one replica holds one gap, and the hand back's resume, or
// its recording_gap notice, ends it.
func takeoverHold(id uuid.UUID) string {
	return takeoverHolds + id.String()
}

// takeoverHolds starts every takeoverHold.
const takeoverHolds = "takeover:"

// recordingGapNotice is the live-bus body of a recording pause or resume. DesktopHold is the take
// over's or desktop sign-in's id, the hold it opens or ends on a desktop recording (a sign-in's notice
// carries no approval). RunEnded, on a resume, is whether the run was over when the hold ended, as
// the replica that ended it knew (endDesktopHold); absent, as an older replica sends it, the
// receiving replica reads it from the run.
type recordingGapNotice struct {
	ApprovalID  uuid.UUID `json:"approval_id"`
	Paused      bool      `json:"paused"`
	Reason      string    `json:"reason"`
	DesktopHold string    `json:"desktop_hold,omitempty"`
	RunEnded    *bool     `json:"run_ended,omitempty"`
}

// writeTakeoverError answers a failed take over or hand back.
func writeTakeoverError(w http.ResponseWriter, r *http.Request, err error) {
	switch {
	case errors.Is(err, store.ErrAlreadyDecided), errors.Is(err, approval.ErrAlreadyDecided):
		writeErrorReason(w, http.StatusConflict, reasonApprovalAlreadyDecided, "this takeover request is no longer open")
	case errors.Is(err, store.ErrTakeoverNotHolder):
		writeErrorReason(w, http.StatusConflict, reasonTakeoverNotHolder, "you do not have control of this run")
	case errors.Is(err, store.ErrNotFound):
		writeErrorReason(w, http.StatusNotFound, reasonApprovalNotFound, "approval not found")
	default:
		writeServerError(w, r, "takeover", err)
	}
}

// takeoverTurnWait bounds the wait for a take over request's turn, a lock connection included. A var only so a test
// need not wait it out.
var takeoverTurnWait = 5 * time.Second

// takeoverTurn waits until no take over of id, on any replica, is between its write and its audit rows. The turn
// orders the rows and guards no write, so one that cannot be taken is logged and the request goes on: a person must
// always be able to take over and to hand back. The caller keeps its own context, which ends with no lock.
func (s *Server) takeoverTurn(ctx context.Context, id uuid.UUID) (end func()) {
	wait, cancel := context.WithTimeout(ctx, takeoverTurnWait) // Lock's own wait starts only once it has a connection
	defer cancel()
	_, end, err := s.locker().Lock(wait, db.NewLockKey(db.TakeoverLockClass, id.String()), takeoverTurnWait)
	if err != nil {
		slog.WarnContext(ctx, "api: a take over's audit rows may be out of order: its turn could not be taken", "approval_id", id, "err", err)
		return func() {}
	}
	return end
}

// handleTakeOverApproval is POST /approvals/{id}/take-over: the caller gets control. On an open
// request it is the first take over (takeover.begin, then recording.pause on a recorded run); on a
// request someone else holds it replaces them (takeover.begin naming who it replaced; the recording
// is already paused).
func (s *Server) handleTakeOverApproval(w http.ResponseWriter, r *http.Request) {
	ap, run, ok := s.loadTakeover(w, r)
	if !ok {
		return
	}
	if run.State != types.RunRunning {
		writeErrorReason(w, http.StatusConflict, reasonAttachNotRunning, "run is not RUNNING; cannot take over (state="+string(run.State)+")")
		return
	}
	tk, can := s.cfg.Approvals.(approvalTakeover)
	if !can {
		writeErrorReason(w, http.StatusNotFound, reasonApprovalNotFound, "approval not found")
		return
	}
	actorType, principal := actorFromRequest(r)
	surface, app := s.takeoverSurface(r.Context(), run)
	endTurn := sync.OnceFunc(s.takeoverTurn(r.Context(), ap.ID))
	defer endTurn()
	got, prev, err := tk.TakeOver(r.Context(), ap.ID, principal)
	if err != nil {
		writeTakeoverError(w, r, err)
		return
	}
	data := map[string]any{"approval_id": got.ID, "surface": surface}
	if prev != "" {
		data["from"] = prev
	} else {
		data["after_ms"] = s.boundNow(r.Context()).Sub(got.RequestedAt).Milliseconds() // requested_at is the database's stamp
	}
	s.recordAudit(r.Context(), s.auditEvent(&got.RunID, actorType, principal, "takeover.begin", got.ID.String(), "success", mustJSON(data)))
	if prev == "" && s.takeoverRecorded(run) {
		s.recordingGap(r.Context(), got, true, map[string]any{})
	}
	if prev == "" && s.desktopRecorded(run) {
		s.PauseDesktopRecording(r.Context(), run, desktopPauseTakeover, takeoverHold(got.ID))
	}
	if prev == "" {
		s.endGapOfAHandBack(r.Context(), run, got.ID)
	}
	endTurn()
	if prev == "" {
		// The first take over answers the request: counted, and a run paused waiting on it thawed. The thaw takes
		// the run's lock, so it follows the turn's end.
		s.approvalResolved(r.Context(), true, got.RunID)
	}
	writeJSON(w, http.StatusOK, takeoverResponse{ApprovalRequest: got, Surface: surface, App: app})
}

// endGapOfAHandBack ends the recorders' hold a first take over just opened when a hand back of the same request
// committed while the take over was still answering: that hand back's resume may have run before this pause, and a
// hold must never outlive a committed hand back. The row is read after the hold is taken, so a hand back that commits
// after this read sends its own resume after the hold exists, on this replica or over the live bus. The hand back
// alone writes the gap's recording.resume row, so one gap has one.
func (s *Server) endGapOfAHandBack(ctx context.Context, run types.AgentRun, id uuid.UUID) {
	cur, err := s.cfg.Approvals.Get(ctx, id)
	if err != nil {
		slog.WarnContext(ctx, "api: a take over's row could not be read again after its pause", "approval_id", id, "err", err)
		return
	}
	if cur.HandedBackAt == nil {
		return
	}
	if s.takeoverRecorded(run) {
		s.noticeRecordingGap(cur, false)
	}
	s.ResumeDesktopRecording(ctx, run, takeoverHold(cur.ID))
}

// handleHandBackApproval is POST /approvals/{id}/hand-back: the person holding control gives it back
// and the agent's `wardyn needs-you` returns. recording.resume (on a recorded run) then
// takeover.close, the order the gap closes in. The hand back stamps the person's presence first, so a
// sweep pass that listed the run as idle before it fails its mark and undoes its freeze. A run frozen
// idle while the person held control is thawed by that stamp, or through approvalClosed when the stamp
// could not thaw it (the run's lock in use, or an earlier failed thaw backing off); neither counts a
// decision. The pause sweep's backstop reads handed_back_at for a hand back whose thaw did not run.
func (s *Server) handleHandBackApproval(w http.ResponseWriter, r *http.Request) {
	ap, run, ok := s.loadHandBack(w, r)
	if !ok {
		return
	}
	actorType, principal := actorFromRequest(r)
	if ap.State == types.ApprovalApproved && ap.HandedBackAt == nil && ap.TakeoverHolder != principal {
		writeErrorReason(w, http.StatusConflict, reasonTakeoverNotHolder, "you do not have control of this run; "+ap.TakeoverHolder+" does")
		return
	}
	tk, can := s.cfg.Approvals.(approvalTakeover)
	if !can {
		writeErrorReason(w, http.StatusNotFound, reasonApprovalNotFound, "approval not found")
		return
	}
	got, err := tk.HandBack(r.Context(), ap.ID, principal, s.cfg.Now().UTC())
	if err != nil {
		writeTakeoverError(w, r, err)
		return
	}
	var held int64
	if got.DecidedAt != nil && got.HandedBackAt != nil {
		held = got.HandedBackAt.Sub(*got.DecidedAt).Milliseconds()
	}
	// A take over still writing its rows writes them first. Nobody takes over after this hand back, so the turn is
	// only waited for, and giving it back, which may be slow, holds up neither the resume nor the answer.
	s.goBackground(s.takeoverTurn(r.Context(), got.ID))
	if s.takeoverRecorded(run) {
		s.recordingGap(r.Context(), got, false, map[string]any{"gap_ms": held})
	}
	s.ResumeDesktopRecording(r.Context(), run, takeoverHold(got.ID))
	s.recordAudit(r.Context(), s.auditEvent(&got.RunID, actorType, principal, "takeover.close", got.ID.String(), "success",
		mustJSON(map[string]any{"approval_id": got.ID, "held_ms": held})))
	_ = s.markPresent(r.Context(), got.RunID, actorType, principal, "presence")
	s.approvalClosed(r.Context(), got.RunID)
	surface, app := s.takeoverSurface(r.Context(), run)
	writeJSON(w, http.StatusOK, takeoverResponse{ApprovalRequest: got, Surface: surface, App: app})
}

// handleDeclineTakeover is POST /approvals/{id}/decline: the person says no and the agent carries
// on without them. A decision like any other (approval.decide, decision DENIED), made under the
// entry rule rather than decide()'s, since only someone who could have taken over may decline.
func (s *Server) handleDeclineTakeover(w http.ResponseWriter, r *http.Request) {
	ap, _, ok := s.loadTakeover(w, r)
	if !ok {
		return
	}
	actorType, principal := actorFromRequest(r)
	got, err := s.cfg.Approvals.Decide(r.Context(), ap.ID, actorType, types.ApprovalDecision{
		State: types.ApprovalDenied, DecidedBy: principal, Reason: "declined",
	})
	if err != nil {
		writeDecideError(w, r, err)
		return
	}
	s.approvalResolved(r.Context(), false, got.RunID)
	writeJSON(w, http.StatusOK, got)
}
