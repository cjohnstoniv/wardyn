// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/recording"
	"github.com/cjohnstoniv/wardyn/internal/rfbfilter"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// validateDesktopControls refuses a desktop rule that is neither allowed nor blocked, or review on any direction
// but download (types.ValidateDesktopControls).
func validateDesktopControls(d *types.DesktopControls) error {
	return types.ValidateDesktopControls(d)
}

// errNoPolicyEnvelope is a run with no run.policy.resolve envelope to read its desktop rules from.
var errNoPolicyEnvelope = errors.New("the run has no recorded policy envelope")

// desktopRulesUnreadableMsg is the refusal when runDesktopPolicy cannot answer.
const desktopRulesUnreadableMsg = "This run's desktop rules could not be read. Try again."

// runDesktopPolicy is one read of the run's run.policy.resolve envelope (effectiveUIApps' source):
// its UI apps, its effective desktop rules under its data_out rule (types.WithDataOut), and that rule, all
// from the same snapshot. The data_out rule is the run row's when it keeps one (runDataOutRule), as every
// other door reads it. A failed read, or a run with no envelope, is an error and never the defaults, which
// allow paste in and upload where the run's rules may block them. The defaults are only for an envelope that
// has no desktop block.
func (s *Server) runDesktopPolicy(ctx context.Context, runID uuid.UUID) ([]types.UIApp, types.DesktopControls, types.TransferRule, error) {
	envelope, _, ok, err := s.runEffectivePolicy(ctx, runID)
	if err != nil {
		return nil, types.DesktopControls{}, "", err
	}
	if !ok {
		return nil, types.DesktopControls{}, "", errNoPolicyEnvelope
	}
	dataOut := envelope.DataOut
	stored, _, err := s.storedRunDataOut(ctx, runID)
	if err != nil {
		return nil, types.DesktopControls{}, "", err
	}
	if stored != nil {
		dataOut = *stored
	}
	return envelope.UIApps, types.WithDataOut(envelope.Desktop, dataOut), dataOut.DataOut(), nil
}

// uiDesktopApp is whether app, by name alone, is a desktop the run's desktop rules govern: the noVNC image's
// app (types.UIAppDesktopName, docs/UI-SANDBOXES.md) and the person's sign-in display inside it
// (desktopSigninApp). A declared app of kind desktop is one too, whatever its name; its session says so
// (uiSession.DesktopKind). Every other app's sockets relay unfiltered.
func uiDesktopApp(app string) bool { return app == types.UIAppDesktopName || app == desktopSigninApp }

// desktopApp is uiDesktopApp for an open session: a desktop by name, or a declared app of kind desktop.
func (sess uiSession) desktopApp() bool { return sess.DesktopKind || uiDesktopApp(sess.App) }

// desktopSession is uiAppIsDesktopSession for an open session, a declared app of kind desktop included.
func (sess uiSession) desktopSession() bool {
	return sess.DesktopKind || uiAppIsDesktopSession(sess.App)
}

// supportDoor is uiSupportDoor for an open session, a declared app of kind desktop included.
func (sess uiSession) supportDoor() supportDoor {
	if sess.desktopSession() {
		return supportDoorDesktop
	}
	return supportDoorWebApps
}

// newDeclaredUISession is newUISession for a declared app. One of kind desktop opens as a desktop's session
// does: its ticket's renewal chain is dropped first, so the session ends with its portal grant
// (ticketActor.sessionExpiry), and DesktopKind is set, so the filter, the recording and the desktop door bind it.
func (s *Server) newDeclaredUISession(run types.AgentRun, ta ticketActor, declared types.UIApp) uiSession {
	desktop := declared.Kind == types.UIAppKindDesktop
	if desktop {
		ta.renewChain = uuid.Nil
	}
	sess := s.newUISession(run, ta, declared.Name, declared.Port, s.uiSessionTTL())
	sess.DesktopKind = desktop
	return sess
}

// refuseDesktopKindApp is uiEnterCommon's desktop doors for a declared app of kind desktop under a name
// uiDesktopApp does not know, asked once the run's policy has named it: deny_interactive, with the doors'
// super-admin exemption, and for a support helper the desktop door on top of the web_apps door
// uiTicketMayEnter asked. A helper without it gets the refusal uiTicketMayEnter gives one without a door.
// True when it has answered.
func (s *Server) refuseDesktopKindApp(w http.ResponseWriter, r *http.Request, run types.AgentRun, ta ticketActor, declared types.UIApp, superAdmin bool) bool {
	if declared.Kind != types.UIAppKindDesktop || uiDesktopApp(declared.Name) {
		return false
	}
	rt := r.WithContext(withTicketActor(r.Context(), ta))
	if (!superAdmin || !s.adminDoorExempt(run)) && s.refuseInteractiveAttach(w, rt, run) {
		return true
	}
	if ta.caller != "" || ta.support == uuid.Nil {
		return false
	}
	if _, v := s.supportMayEnter(r.Context(), run, ta.principal, ta.support, supportDoorDesktop); v == supportOK {
		return false
	}
	s.auditUI(&run.ID, types.ActorHuman, ta.principal, "ui.authorize", declared.Name, "denied",
		ta.withVia(map[string]any{"reason": "not the run owner"}))
	writeErrorReason(w, http.StatusForbidden, reasonUIGatewayTicketRunMismatch, "attach ticket does not authorize this run")
	return true
}

// uiFilterUpgrade puts the clipboard filter on a desktop's relayed WebSocket. That socket is RFB
// or it closes (rfbfilter): a desktop whose server does not speak RFB is closed and audited. A 101
// that negotiates an extension is refused: uiRewrite offers none on a desktop, and a compressed
// frame would hide the RFB stream from the filter. The browser's frames are checked first, as a
// WebSocket server checks a client's (rfbfilter.CheckBrowserFrames): one that breaks the protocol is
// refused here, and named, rather than passed on to the desktop's own server.
// The check is on ReverseProxy's writes to the desktop, so every byte the desktop gets goes through it,
// and it checks them up to the browser's close frame; what net/http buffered past the upgrade request is
// not relayed at all. Other apps' sockets pass untouched.
func (s *Server) uiFilterUpgrade(resp *http.Response, sess uiSession) error {
	if !sess.desktopApp() {
		return nil
	}
	if resp.Header.Get("Sec-WebSocket-Extensions") != "" {
		return errors.New("the sandbox negotiated a WebSocket extension the relay did not offer")
	}
	body, ok := resp.Body.(io.ReadWriteCloser)
	if !ok {
		return nil // ReverseProxy refuses a 101 without a writable body itself
	}
	ctx := resp.Request.Context()
	_, d, _, err := s.runDesktopPolicy(ctx, sess.Run)
	if err != nil {
		slog.WarnContext(ctx, "wardynd: desktop rules unreadable; the desktop socket is refused", "run_id", sess.Run, "err", err)
		return uiFail(ctx, http.StatusServiceUnavailable, reasonDesktopRulesUnreadable, desktopRulesUnreadableMsg)
	}
	rules := rfbfilter.Rules{PasteIn: d.PasteIn == types.TransferAllowed, CopyOut: d.CopyOut == types.TransferAllowed}
	// A run that cannot be read is taken as recorded: that only refuses pixels in a format the browser does not
	// ask for. One known to be recorded is not relayed without its recorder.
	run, rerr := s.cfg.Store.GetRun(ctx, sess.Run)
	rules.Recorded = rerr != nil || s.recordsDesktopApp(run, sess)
	rec := desktopConnRecorder(resp.Request)
	switch {
	case rec != nil:
		body = recording.ReadSide(body, rec, func() {}) // the recording is stored when the dialed socket closes (recordedConn)
	case rerr == nil && rules.Recorded:
		return errors.New("the desktop's connection has no screen recorder")
	}
	filtered := rfbfilter.Wrap(body, rules, func(ev rfbfilter.Event) { s.auditUIClipboard(sess, ev) }, func(err error) {
		slog.WarnContext(ctx, "wardynd: ui relay closed a desktop socket it could not follow", "run_id", sess.Run, "app", sess.App, "err", err)
		stopRefusedRecording(rec, err)
		if errors.Is(err, rfbfilter.ErrNotRFB) {
			s.auditUISession(sess, "ui.clipboard.transfer", "", "failure", map[string]any{"app": sess.App, "reason": "not_rfb"})
		}
	})
	if s.uiDesktopSink != nil {
		filtered.SetSink(s.uiDesktopSink(sess))
	}
	resp.Body = filtered.CheckBrowserFrames()
	return nil
}

// auditUIClipboard records one cut text by direction and size. Never its content, nor a digest
// of it (a hash of a pasted password confirms a guess offline): the filter hands over neither.
func (s *Server) auditUIClipboard(sess uiSession, ev rfbfilter.Event) {
	if ev.Input != "" {
		s.auditUISession(sess, "ui.input.drop", ev.Input, "denied", map[string]any{"app": sess.App, "input": ev.Input})
		return
	}
	outcome := "success"
	if !ev.Allowed {
		outcome = "denied"
	}
	s.auditUISession(sess, "ui.clipboard.transfer", string(ev.Direction), outcome,
		map[string]any{"app": sess.App, "direction": string(ev.Direction), "bytes": ev.Bytes})
}
