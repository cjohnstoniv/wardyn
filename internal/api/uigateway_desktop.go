// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

// The desktop of a Linux VM run (machine_kind linux_vm) on the UI gateway: the same ticket → bind → enter → cookie
// hand-off as a UI app (uigateway.go), with three differences.
//   - Nothing inside the sandbox is reached. The display is QEMU's RFB server on a unix socket outside the guest,
//     opened through the runner (runner.DesktopDialer), so the guest cannot tamper with it and no exec or socat runs there.
//   - The page is Wardyn's own viewer, desktop.html from the console bundle (WARDYN_UI_DIR), not sandbox-authored
//     content. Its RFB bytes ride one WebSocket, /r/<run>/__desktop/__rfb.
//   - The session is narrower than a UI app's: at most uiDesktopSessionTTL (1 h) instead of the relay's 8 h default,
//     and Close ends it for every copy of the cookie, not just the tab.
//
// The door obeys both limits an app or a terminal obeys: deny_ui_apps (refuseUIAppsDenied, already checked by
// uiEnterCommon) and deny_interactive (refuseInteractiveAttach). A desktop is a person driving the machine and rides
// the UI gateway, so reading only one of the two would let it reach a run that a policy had closed to the other.
package api

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"html"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"
	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/recording"
	"github.com/cjohnstoniv/wardyn/internal/rfbfilter"
	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

const (
	// uiDesktopAppName is the desktop's app segment. A declared ui_app can never be named it
	// (uiAppNameRE starts with an alphanumeric), so the two never share a cookie or a path.
	uiDesktopAppName = "__desktop"
	// uiDesktopSessionTTL bounds one desktop session, whatever WARDYN_UI_SANDBOX_SESSION_TTL allows.
	uiDesktopSessionTTL = time.Hour
	// uiDesktopRecheck is how often an open desktop stream re-checks its person and its run.
	uiDesktopRecheck = 30 * time.Second
	// uiDesktopRecheckWait bounds one re-check's reads, so a store that hangs can't leave a stream relaying
	// unchecked up to its session's bound while the check waits. It bounds every command start's last read under
	// the run's start lock too (startRead).
	uiDesktopRecheckWait = 10 * time.Second
	uiDesktopViewer      = "desktop.html"
	uiDesktopRFB         = "/__rfb"
	uiDesktopClose       = "/__close"
	uiDesktopAssets      = "/assets/"

	// uiDesktopClosedRecheck is how often an open desktop stream re-reads the Closed set, so a Close
	// on another replica ends it within this bound.
	uiDesktopClosedRecheck = 15 * time.Second

	uiTicketInvalidMsg = "Invalid, expired, or already-used attach ticket"
	uiNoSessionMsg     = "No valid UI session for this run — open the app again from its run page"
	uiNoDesktopMsg     = "This run has no desktop: only a desktop VM run has one"
	// desktopUnconfirmedMsg is the close words of a stream whose access checks went unanswered for the session budget.
	desktopUnconfirmedMsg = "Wardyn could not confirm access to this desktop. It reconnects when the service is back."
)

// The desktop stream's close codes (RFC 6455 private range): the viewer tells an ended session or
// run, which it must not retry, from a desktop that is not reachable yet, which it retries.
const (
	desktopCloseSessionEnded  websocket.StatusCode = 4001
	desktopCloseRunEnded      websocket.StatusCode = 4002
	desktopCloseNotAuthorized websocket.StatusCode = 4003
	desktopCloseUnreachable   websocket.StatusCode = 4004
	// desktopCloseWatchEnded: a re-check ended a background run's watch. It says so, never the hour's words.
	desktopCloseWatchEnded websocket.StatusCode = 4005
	// desktopCloseWindowOpen: a window is open on the Mac, so a stream with control ends (one keyboard at a
	// time). The viewer says so and sends the person to the run page, never retrying.
	desktopCloseWindowOpen websocket.StatusCode = 4006
)

// desktopWindowOpenMsg is desktopCloseWindowOpen's reason, for a window on the Mac or on the person's own
// computer. A close reason holds at most 123 bytes; a longer one drops the connection with no close frame.
const desktopWindowOpenMsg = "A window is open on the person's computer, so this desktop only watches. Open it again from the run page to watch it."

// uiDesktopSessions is the process-local state of desktop sessions, keyed by uiReassertKey: a cache
// of those known closed (until the cookie would have expired anyway) and the streams still open.
type uiDesktopSessions struct {
	mu     sync.Mutex
	closed map[string]int64
	live   map[string]map[uint64]context.CancelFunc
	next   uint64
	// recheckEvery replaces uiDesktopRecheck: tests only, so a re-check can be observed without its wait.
	recheckEvery time.Duration
	// recheckWait replaces uiDesktopRecheckWait: tests only, the same.
	recheckWait time.Duration
}

func (s *Server) uiSessionTTLFor(sess uiSession) time.Duration {
	if sess.Desktop {
		return min(s.uiSessionTTL(), uiDesktopSessionTTL)
	}
	return s.uiSessionTTL()
}

// uiDesktopClosedKey is the Closed set's key for sess in the store: a digest, never principal text.
func uiDesktopClosedKey(sess uiSession) string {
	sum := sha256.Sum256([]byte(uiReassertKey(sess)))
	return hex.EncodeToString(sum[:])
}

// uiDesktopClosedHere reports whether this process knows sess closed (its cache), dropping expired entries.
func (s *Server) uiDesktopClosedHere(sess uiSession, now time.Time) bool {
	d := &s.uiDesktop
	d.mu.Lock()
	defer d.mu.Unlock()
	for k, exp := range d.closed {
		if now.Unix() >= exp {
			delete(d.closed, k)
		}
	}
	_, ok := d.closed[uiReassertKey(sess)]
	return ok
}

// uiDesktopClosedRead reports whether sess was closed on any replica, and whether the store could not say. Only a
// closed answer is cached: an open one is read from the store every time.
func (s *Server) uiDesktopClosedRead(ctx context.Context, sess uiSession, now time.Time) (closed, unread bool) {
	if s.uiDesktopClosedHere(sess, now) {
		return true, false
	}
	st, ok := s.cfg.Store.(store.UIDesktopClosedStore)
	if !ok {
		slog.WarnContext(ctx, "wardynd: desktop session refused: this store keeps no Closed set", "run_id", sess.Run)
		return false, true
	}
	closed, err := st.UIDesktopClosed(ctx, uiDesktopClosedKey(sess), now)
	if err != nil {
		slog.WarnContext(ctx, "wardynd: desktop session refused: the Closed set could not be read", "run_id", sess.Run, "err", err)
		return false, true
	}
	if closed {
		s.cacheDesktopClosed(sess)
	}
	return closed, false
}

func (s *Server) cacheDesktopClosed(sess uiSession) {
	d := &s.uiDesktop
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.closed == nil {
		d.closed = map[string]int64{}
	}
	d.closed[uiReassertKey(sess)] = sess.Expires
}

// closeDesktop ends sess: its cookie is refused from now on on every replica, wherever it was
// copied, and every stream it opened here is cut (one on another replica ends at its next
// uiDesktopClosedRecheck). An error means nothing was closed: the Close was not stored.
func (s *Server) closeDesktop(ctx context.Context, sess uiSession) error {
	st, ok := s.cfg.Store.(store.UIDesktopClosedStore)
	if !ok {
		return errors.New("this store keeps no desktop Closed set")
	}
	if err := st.CloseUIDesktop(ctx, uiDesktopClosedKey(sess), time.Unix(sess.Expires, 0)); err != nil {
		return err
	}
	s.cacheDesktopClosed(sess)
	d := &s.uiDesktop
	d.mu.Lock()
	defer d.mu.Unlock()
	for _, cancel := range d.live[uiReassertKey(sess)] {
		cancel()
	}
	return nil
}

// trackDesktop registers an open stream of sess, cancelled by closeDesktop; the returned func forgets it.
func (s *Server) trackDesktop(sess uiSession, cancel context.CancelFunc) func() {
	d := &s.uiDesktop
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.live == nil {
		d.live = map[string]map[uint64]context.CancelFunc{}
	}
	key := uiReassertKey(sess)
	if d.live[key] == nil {
		d.live[key] = map[uint64]context.CancelFunc{}
	}
	d.next++
	id := d.next
	d.live[key][id] = cancel
	return func() {
		d.mu.Lock()
		defer d.mu.Unlock()
		delete(d.live[key], id)
		if len(d.live[key]) == 0 {
			delete(d.live, key)
		}
	}
}

// uiEnterDesktop is uiEnterCommon's arm for the desktop, past the checks every app shares (the
// ticket, the person, background-only, deny_ui_apps, a RUNNING run that is not kept).
func (s *Server) uiEnterDesktop(w http.ResponseWriter, r *http.Request, run types.AgentRun, ta ticketActor, superAdmin bool, redirectStatus int) {
	if !run.MachineKind.IsVM() {
		s.auditUI(&run.ID, types.ActorHuman, ta.principal, "ui.authorize", uiDesktopAppName, "denied",
			ta.withVia(map[string]any{"reason": "the run is not a desktop VM"}))
		writeErrorReason(w, http.StatusForbidden, reasonUIGatewayAppNotDeclared, uiNoDesktopMsg)
		return
	}
	off, err := s.macOSDesktopSignInsOffRead(r.Context(), run)
	if err != nil && !ta.admitBy.IsZero() {
		refuseIssuerOpeningUnread(r.Context(), w, "site config", uiSessionUnverifiableMsg, err)
		return
	}
	if off {
		s.auditUI(&run.ID, types.ActorHuman, ta.principal, "ui.authorize", uiDesktopAppName, "denied",
			ta.withVia(map[string]any{"reason": "the agent does not allow sign-ins in a desktop, which a macOS desktop cannot block"}))
		writeErrorReason(w, http.StatusForbidden, reasonDesktopSignInsOff, macOSDesktopSignInsOffMsg(run.Agent))
		return
	}
	if (!superAdmin || !s.adminDoorExempt(run)) && s.uiDesktopDoor(w, r, run.ID, true, func(w http.ResponseWriter) bool {
		return s.refuseInteractiveAttach(w, r.WithContext(withTicketActor(r.Context(), ta)), run)
	}) {
		return
	}
	sess := s.newUISession(run, ta, uiDesktopAppName, 0, min(s.uiSessionTTL(), uiDesktopSessionTTL))
	sess.Desktop = true
	// A background run reaches here only through the watch door; interactive sessions stay unpinned.
	sess.ViewOnly = run.BackgroundOnly() && ticketOpensBackgroundWatch(ta, uiDesktopAppName)
	data := withBackgroundWatch(sess.backgroundWatch(), map[string]any{"app": uiDesktopAppName, "machine_kind": string(run.MachineKind)})
	s.startUISession(w, r, run, ta, sess, withViewOnly(sess.ViewOnly || s.desktopViewOnly(r.Context(), run), data), "/", redirectStatus)
}

// handleDesktopRelay serves /r/<run>/__desktop/...: the viewer's own files (no session: they are the
// console bundle's public assets), then, with a desktop session for this run, the viewer page, the
// RFB stream and Close.
func (s *Server) handleDesktopRelay(w http.ResponseWriter, r *http.Request, runID uuid.UUID) {
	rest := strings.TrimPrefix(r.URL.Path, uiRelayPrefix(runID, uiDesktopAppName))
	if strings.HasPrefix(rest, uiDesktopAssets) {
		s.serveDesktopAsset(w, r, strings.TrimPrefix(rest, uiDesktopAssets))
		return
	}
	sess, ok := s.decodeUISession(r, s.cfg.Now())
	if !ok || sess.Run != runID || !sess.Desktop {
		if rest == "/" && s.serveDesktopRefusal(w, r, runID, uiNoSessionMsg) {
			return
		}
		writeErrorReason(w, http.StatusForbidden, reasonUIGatewayNoSession, uiNoSessionMsg)
		return
	}
	if sess.closedUnread { // an issuer portal's session whose Closed set could not be read in its bound
		writeErrorReason(w, http.StatusServiceUnavailable, uiDeniedReasonRevocationUnavailable, uiSessionUnverifiableMsg)
		return
	}
	checkStart := time.Now() // an issuer portal's open stream is re-checked from here (desktopIssuerCut)
	actx, acancel := issuerAdmitCtx(r.Context(), sess)
	end, de := s.uiReassertRelayEnd(actx, sess)
	acancel()
	if de != nil {
		writeErrorReason(w, de.status, de.reason, de.msg)
		return
	}
	switch {
	case rest == "/" && r.Method == http.MethodGet:
		boot := map[string]any{
			"state": "open", "expires": sess.Expires,
			"rfb":   s.uiBasePath() + uiRelayPrefix(runID, uiDesktopAppName) + uiDesktopRFB,
			"close": s.uiBasePath() + uiRelayPrefix(runID, uiDesktopAppName) + uiDesktopClose,
		}
		boot["approvals"] = s.uiBasePath() + uiRelayPrefix(runID, uiDesktopAppName) + uiDesktopApprovals
		// From the signed session, so the viewer's strip is right even if the run below can't be read.
		if sess.backgroundWatch() {
			boot["view_only"], boot["background"] = true, true
		}
		// Who is looking and at which run, for the viewer's watermark; the organisation's rule says whether it may be off.
		boot["watermark"] = s.desktopWatermarkFor(r.Context(), sess.Email, sess.Principal, runID.String())
		// The run's machine kind, so the viewer names a macOS desktop while it starts. A run that
		// cannot be read is served without it: the viewer then says what it says of any desktop.
		if run, err := s.cfg.Store.GetRun(r.Context(), runID); err == nil {
			if run.MachineKind != "" {
				boot["machine_kind"] = string(run.MachineKind)
				if s.desktopViewOnly(r.Context(), run) {
					boot["view_only"] = true
				}
			}
			// The run's name and page, for the viewer's way back to it: both or neither. Only on an open
			// session's page, never on a refusal, which anyone holding the link is shown.
			if href := s.desktopRunHref(runID); run.Title != "" && href != "" {
				boot["run_title"], boot["run_href"] = run.Title, href
			}
		}
		s.serveDesktopViewer(w, r, runID, boot, http.StatusOK)
	case rest == uiDesktopRFB:
		s.serveDesktopRFB(w, r, sess, checkStart, end)
	case rest == uiDesktopClose && r.Method == http.MethodPost:
		if err := s.closeDesktop(r.Context(), sess); err != nil {
			slog.WarnContext(r.Context(), "wardynd: desktop Close could not be stored", "run_id", runID, "err", err)
			writeErrorReason(w, http.StatusServiceUnavailable, reasonStoreError, "could not close this desktop session; try again")
			return
		}
		http.SetCookie(w, &http.Cookie{Name: uiCookieName, Value: "", Path: s.uiBasePath() + uiCookiePath(runID, uiDesktopAppName),
			HttpOnly: true, SameSite: http.SameSiteLaxMode, Secure: s.cfg.OIDCSecureCookies, MaxAge: -1})
		w.WriteHeader(http.StatusNoContent)
	case rest == uiDesktopApprovals && r.Method == http.MethodGet:
		s.serveDesktopApprovals(w, r, runID)
	default:
		writeErrorReason(w, http.StatusNotFound, reasonUIGatewayNotFound, "not found on the Wardyn UI gateway (open an app from the run detail page)")
	}
}

// desktopRunHref is the run's page on the console, absolute because the viewer is served from the gateway's
// origin: the console's origin as WARDYN_OIDC_REDIRECT_URL names it (uiOriginIsConsole) and its base path. ""
// when no http(s) console URL is configured.
func (s *Server) desktopRunHref(runID uuid.UUID) string {
	u, err := url.Parse(strings.TrimSpace(s.cfg.OIDCRedirectURL))
	if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") {
		return ""
	}
	return u.Scheme + "://" + u.Host + s.cfg.BasePath + "/runs/" + runID.String()
}

// serveDesktopAsset serves one file of the console bundle's assets/ directory, the viewer's script
// and styles. http.Dir refuses a path that climbs out of it.
func (s *Server) serveDesktopAsset(w http.ResponseWriter, r *http.Request, name string) {
	if s.cfg.UIDir == "" || name == "" || strings.Contains(name, "/") {
		http.NotFound(w, r)
		return
	}
	f, err := http.Dir(filepath.Join(s.cfg.UIDir, "assets")).Open(name)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil || info.IsDir() {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
	http.ServeContent(w, r, name, info.ModTime(), f)
}

// uiDesktopLinkRefused answers a desktop link opened a second time, or too late, with the viewer's
// refusal page and the gateway's words; false (nothing written) for any other app, or with no viewer.
func (s *Server) uiDesktopLinkRefused(w http.ResponseWriter, r *http.Request, runID uuid.UUID, app string) bool {
	return app == uiDesktopAppName && s.serveDesktopRefusal(w, r, runID, uiTicketInvalidMsg)
}

// serveDesktopRefusal answers a desktop link that no longer opens anything with the viewer's refusal
// page, carrying the gateway's words; false when there is no viewer to serve (no WARDYN_UI_DIR).
func (s *Server) serveDesktopRefusal(w http.ResponseWriter, r *http.Request, runID uuid.UUID, said string) bool {
	return s.serveDesktopViewer(w, r, runID, map[string]any{"state": "refused", "said": said}, http.StatusForbidden)
}

// serveDesktopViewer writes desktop.html with its assets rooted under the run's desktop path (the
// bundle is built with a relative base, ui/vite.config.ts) and data-wardyn-desktop carrying what the
// viewer needs. The page is Wardyn's own: a strict CSP, and no framing by any other page.
func (s *Server) serveDesktopViewer(w http.ResponseWriter, r *http.Request, runID uuid.UUID, data map[string]any, status int) bool {
	if s.cfg.UIDir == "" {
		return false
	}
	raw, err := os.ReadFile(filepath.Join(s.cfg.UIDir, uiDesktopViewer))
	if err != nil {
		return false
	}
	attr, _ := json.Marshal(data)
	root := s.uiBasePath() + uiRelayPrefix(runID, uiDesktopAppName) + "/"
	page := strings.NewReplacer(`="./`, `="`+root, `data-wardyn-desktop=""`, `data-wardyn-desktop="`+html.EscapeString(string(attr))+`"`).Replace(string(raw))
	h := w.Header()
	h.Set("Content-Type", "text/html; charset=utf-8")
	h.Set("Cache-Control", "no-store")
	h.Set("Content-Security-Policy", "default-src 'self'; connect-src 'self'; img-src 'self' data: blob:; frame-ancestors 'none'; base-uri 'none'; form-action 'none'")
	h.Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(status)
	_, _ = io.WriteString(w, page)
	return true
}

// serveDesktopRFB carries the VM's display between the viewer's WebSocket and the runner, re-checking
// the person and the run as uiDial does, and ending at the session's bound, at Close, when the run
// stops, or when the person may no longer enter it.
func (s *Server) serveDesktopRFB(w http.ResponseWriter, r *http.Request, sess uiSession, checkStart, end time.Time) {
	viewer := &viewerHijack{ResponseWriter: w}
	// An issuer portal's stream is cut from beside it, from before its setup reads and the upgrade, so neither
	// they nor the start lock and the dial below delay its re-check; a cut ends their context.
	base, upgrade, cut, stopCut := s.desktopIssuerCut(r, viewer, sess, checkStart, end)
	defer stopCut()
	// Its setup reads run under the session's opening deadline (issuerAdmitCtx), on the cut's context, so a read
	// that stalls answers 503 within the bound; the stream then lives on base.
	actx, acancel := issuerAdmitCtx(base, sess)
	defer acancel()
	// The run's desktop rules, read once before the socket opens: rules that cannot be read refuse the
	// stream, never relay it under the defaults (runDesktopPolicy, as the novnc relay does).
	_, rules, _, err := s.runDesktopPolicy(actx, sess.Run)
	if err != nil {
		slog.WarnContext(r.Context(), "wardynd: desktop rules unreadable; the desktop stream is refused", "run_id", sess.Run, "err", err)
		writeErrorReason(upgrade, http.StatusServiceUnavailable, reasonDesktopRulesUnreadable, desktopRulesUnreadableMsg)
		return
	}
	// A recorded run's stream keeps no frames while the run's row says its agent is paused to sign in or
	// a take over is open, from the first frame and at each vmSignInRecheck after; a mark or take over
	// that cannot be read refuses the stream rather than record it.
	signIn, err := s.watchVMSignIn(actx, sess.Run)
	if err != nil {
		writeErrorReason(upgrade, http.StatusServiceUnavailable, reasonDesktopSignInsUnavailable, desktopSignInsUnreadableMsg)
		return
	}
	defer signIn.stop()
	ws, err := websocket.Accept(upgrade, r, &websocket.AcceptOptions{Subprotocols: []string{"binary"}})
	if err != nil {
		return // Accept answered the request
	}
	c := desktopSocket{ws}
	// ctx ends the stream at the bound and at Close; the socket itself lives on the request, so the
	// stream can tell the viewer why before it goes.
	// A window that opens on the Mac ends a stream with control with errMacWindowTookControl as its cause.
	yielding, yield := context.WithCancelCause(base)
	defer yield(nil)
	ctx, cancel := context.WithDeadline(yielding, time.Unix(sess.Expires, 0))
	defer cancel()
	go signIn.watch(ctx) // from here on, so a pause during the dial is held before the first frame
	untrack := s.trackDesktop(sess, cancel)
	defer untrack()
	// A Close here between this request's decode and trackDesktop cancelled nothing of this stream.
	if s.uiDesktopClosedHere(sess, s.cfg.Now()) {
		_ = c.Close(desktopCloseSessionEnded, "this desktop session ended")
		return
	}

	run, code, why, _ := s.desktopBoundedRunCheck(ctx, sess)
	if code != 0 {
		_ = c.Close(code, why)
		return
	}
	dd, ok := s.cfg.Runner.(runner.DesktopDialer)
	if !ok {
		_ = c.Close(desktopCloseUnreachable, "no runner configured; UI apps unavailable")
		return
	}
	// An issuer portal's stream starts nothing in the sandbox at or after its dispatch time, its check's start
	// plus uiDispatchFresh: not the thaw, not the dial (uigateway_dispatch.go).
	by, gated := checkStart.Add(uiDispatchFresh()), issuerPortalPerson(sess.Via, sess.Principal)
	past := func() bool { return gated && !time.Now().Before(by) }
	// A watch is not a person entering: it neither resumes the run nor stamps presence nor keeps the run alive.
	watch := sess.backgroundWatch()
	if past() {
		_ = c.Close(desktopCloseUnreachable, uiSessionUnverifiableMsg)
		return
	}
	if !watch {
		if s.desktopThaw(ctx, run, sess, gated, by) != nil {
			_ = c.Close(desktopCloseUnreachable, "run is paused and could not be resumed; try again")
			return
		}
	}
	release, ok := s.acquireUIConn(sess.Run)
	switch {
	case !ok && !gated: // the run's idle relay connections may hold its slots
		release, ok = s.uiSlotAfterIdleClose(sess.Run)
	case !ok: // an issuer portal's stream does not wait on the close; its retry finds the slot
		s.uiIdleCloseAsync()
	}
	if !ok {
		_ = c.Close(desktopCloseUnreachable, uiConnCapMsg)
		return
	}
	defer release()
	display, run, code, why := s.openDesktopDisplay(ctx, sess, dd, gated, by)
	if code != 0 {
		_ = c.Close(code, why)
		return
	}
	defer func() { _ = display.Close() }()
	if past() { // installed only before the dispatch time: no frame is relayed from a display returned late
		_ = c.Close(desktopCloseUnreachable, uiSessionUnverifiableMsg)
		return
	}

	if !watch {
		go s.attachKeepalive(ctx, sess.Run)
	}
	opened := s.cfg.Now()
	// One keyboard at a time: while a window is open on the Mac or on the person's own computer, this stream only watches.
	viewOnly := sess.ViewOnly || s.desktopViewOnly(ctx, run)
	yielded := func() {} // forgets this stream's control; a window waits for it, never for the close frame
	if !viewOnly && run.MachineKind.IsVM() {
		// A stream with control is known to a window that opens (macWindowYieldControl), a Mac's or a local one.
		// Registered before the windows are looked for once more, so a window that opened since viewOnly was read
		// ends this stream instead of running beside it.
		yielded = s.desktopControl.track(sess.Run, func() { yield(errMacWindowTookControl) })
		defer yielded()
		if s.windowLeasesOn() {
			s.startWindowKeeper() // fences this stream even on a replica that never opens a window
		}
		if s.macWindows.open(sess.Run) != nil || s.localWindows.open(sess.Run) != nil ||
			(s.windowLeasesOn() && s.windowLeaseLive(ctx, sess.Run)) {
			yielded()
			_ = c.Close(desktopCloseWindowOpen, desktopWindowOpenMsg)
			return
		}
	}
	s.auditUISession(sess, "ui.open", uiDesktopAppName, "success", withBackgroundWatch(watch, withViewOnly(viewOnly, map[string]any{"app": uiDesktopAppName})))
	defer func() {
		s.auditUISession(sess, "ui.close", uiDesktopAppName, "success",
			withBackgroundWatch(watch, withViewOnly(viewOnly, map[string]any{"app": uiDesktopAppName, "duration_sec": int(s.cfg.Now().Sub(opened).Seconds())})))
	}()

	conn := websocket.NetConn(r.Context(), ws, websocket.MessageBinary)
	recorded, rec := s.recordVMDisplay(run, sess, &wsFramed{raw: display, wsUnframer: wsUnframer{w: display}})
	filtered := s.desktopClipboardFilter(ctx, sess, rules, viewOnly, rec, recorded)
	defer func() { _ = filtered.Close() }()
	// A window waits for this stream's control to end (yielded), so its input stops before the close frame goes.
	windowOpened := func() {
		_ = filtered.Close()
		yielded()
		_ = c.Close(desktopCloseWindowOpen, desktopWindowOpenMsg)
	}
	s.relayDesktopStream(r.Context(), ctx, sess, c, ws, conn, viewer, filtered, windowOpened, cut != nil)
}

// openDesktopDisplay dials the run's display under its start lock, on the run as it stands there (returned), a
// watch's too: a run that ended since serveDesktopRFB's check opens no display. A gated stream's (an issuer
// portal's) lock wait and dial end at its dispatch time by. A display not opened comes back as a close code and why.
func (s *Server) openDesktopDisplay(ctx context.Context, sess uiSession, dd runner.DesktopDialer, gated bool,
	by time.Time) (io.ReadWriteCloser, types.AgentRun, websocket.StatusCode, string) {
	sctx, budget := ctx, execStartBudget
	if gated {
		sctx = runner.WithStartCutoff(ctx, by) // the lock's wait ends then, and a runner's start CALL is refused after it
	}
	h, err := s.lockStart(sctx, sess.Run)
	if err != nil {
		return nil, types.AgentRun{}, desktopCloseUnreachable, lockUnavailableMsg
	}
	run, code, why, _ := s.desktopBoundedRunCheck(h.ctx, sess)
	if code != 0 {
		h.release()
		return nil, run, code, why
	}
	if gated {
		if !time.Now().Before(by) { // no dial is started with no time left
			h.release()
			return nil, run, desktopCloseUnreachable, uiSessionUnverifiableMsg
		}
		budget = min(budget, time.Until(by))
	}
	display, err := startAdmitted(s, sctx, h, budget,
		func(ctx context.Context) (io.ReadWriteCloser, error) { return dd.DialDesktop(ctx, run.SandboxRef) },
		func(d io.ReadWriteCloser) { _ = d.Close() })
	switch {
	case startCut(err):
		return nil, run, desktopCloseUnreachable, err.Error()
	case err != nil:
		return nil, run, desktopCloseUnreachable, uiExecFailMsg(ctx, "open the desktop", err)
	}
	return display, run, 0, ""
}

// relayDesktopStream carries frames both ways until either side ends, the stream's bound or Close lands, or a
// re-check ends the session, and tells the viewer why with the stream's close code (serveDesktopRFB). With
// watched set, the run's re-check runs beside the stream (desktopIssuerCut) and only the Closed set is read here.
// A re-check that refuses ends the stream at once; one that could not read (unread) rides the session budget,
// asking again every few seconds, and ends the stream with desktopCloseUnreachable once the budget runs out.
func (s *Server) relayDesktopStream(reqCtx, ctx context.Context, sess uiSession, c desktopSocket, ws *websocket.Conn,
	conn net.Conn, viewer *viewerHijack, filtered *rfbfilter.Conn, windowOpened func(), watched bool) {
	done := make(chan struct{}, 2)
	go func() {
		_ = relayViewer(reqCtx, ws, filtered)
		if err := viewer.frames.Refused(); err != nil {
			filtered.Refuse(err) // a frame the library would have refused unnamed
		}
		done <- struct{}{}
	}()
	go func() { _, _ = io.Copy(&wsUnframer{w: conn}, filtered); done <- struct{}{} }()
	tick := time.NewTicker(cmp.Or(s.uiDesktop.recheckEvery, uiDesktopRecheck))
	defer tick.Stop()
	recheck, moved := tick.C, s.sponsorMoves.next()
	if watched {
		recheck, moved = nil, nil
	}
	closedTick := time.NewTicker(cmp.Or(s.uiDesktopClosedEvery, uiDesktopClosedRecheck))
	defer closedTick.Stop()
	b := s.newSessionBudget(ctx, uiWatchID(sess, sessionSurfaceDesktop))
	defer b.leave()
	for {
		select {
		case <-done:
			if windowTookControl(ctx) {
				windowOpened()
				return
			}
			_ = c.Close(desktopCloseUnreachable, "the desktop closed the connection")
			return
		case <-ctx.Done():
			// A window that opened, the bound, Close, or the browser leaving: only the first three are told.
			switch {
			case windowTookControl(ctx):
				windowOpened()
			case errors.Is(ctx.Err(), context.DeadlineExceeded) || s.uiDesktopClosedHere(sess, s.cfg.Now()):
				_ = c.Close(desktopCloseSessionEnded, "this desktop session ended")
			}
			return
		case <-closedTick.C:
			// A Close on another replica ends the stream; a Closed set that cannot be read ends it once the budget runs out.
			code, why, unread := s.desktopBoundedClosedCheck(ctx, sess)
			if desktopStep(ctx, c, b, sess, "closed", code, why, unread) {
				return
			}
		case <-moved:
			moved = s.sponsorMoves.next()
			_, code, why, unread := s.desktopBoundedRunCheck(ctx, sess)
			if desktopStep(ctx, c, b, sess, "run", code, why, unread) {
				return
			}
		case <-recheck:
			_, code, why, unread := s.desktopBoundedRunCheck(ctx, sess)
			if desktopStep(ctx, c, b, sess, "run", code, why, unread) {
				return
			}
		case <-b.retryC():
			if b.retrying("closed") {
				code, why, unread := s.desktopBoundedClosedCheck(ctx, sess)
				if desktopStep(ctx, c, b, sess, "closed", code, why, unread) {
					return
				}
			}
			if recheck != nil && b.retrying("run") {
				_, code, why, unread := s.desktopBoundedRunCheck(ctx, sess)
				if desktopStep(ctx, c, b, sess, "run", code, why, unread) {
					return
				}
			}
		}
	}
}

// withViewOnly marks an audit row of a view-only desktop session.
func withViewOnly(viewOnly bool, data map[string]any) map[string]any {
	if viewOnly {
		data["view_only"] = true
	}
	return data
}

// withBackgroundWatch marks an audit row of a background run's watch: view only, and background.
func withBackgroundWatch(watch bool, data map[string]any) map[string]any {
	if watch {
		data["view_only"], data["background"] = true, true
	}
	return data
}

// windowTookControl reports that ctx's stream ended because a window opened on the Mac (macWindowYieldControl).
func windowTookControl(ctx context.Context) bool {
	return errors.Is(context.Cause(ctx), errMacWindowTookControl)
}

// desktopSocket closes with words cut to what a close frame carries (123 bytes).
type desktopSocket struct{ *websocket.Conn }

func (d desktopSocket) Close(code websocket.StatusCode, why string) error {
	if len(why) > 123 {
		why = strings.ToValidUTF8(why[:123], "")
	}
	return d.Conn.Close(code, why)
}

// desktopBoundedRunCheck is desktopRunCheck under uiDesktopRecheckWait: a read that runs out of it is a read that failed.
func (s *Server) desktopBoundedRunCheck(ctx context.Context, sess uiSession) (types.AgentRun, websocket.StatusCode, string, bool) {
	ctx, cancel := context.WithTimeout(ctx, cmp.Or(s.uiDesktop.recheckWait, uiDesktopRecheckWait))
	defer cancel()
	return s.desktopRunCheck(ctx, sess)
}

// desktopBoundedClosedCheck is an open stream's read of the Closed set under uiDesktopRecheckWait, answering the
// close code and words that end it, or 0 while it may go on, and whether the answer is a read that failed
// (unread). A watch that can't be verified ends as any re-check ends a watch; a session its person closed says
// so, and any other session keeps the one answer it has.
func (s *Server) desktopBoundedClosedCheck(ctx context.Context, sess uiSession) (websocket.StatusCode, string, bool) {
	ctx, cancel := context.WithTimeout(ctx, cmp.Or(s.uiDesktop.recheckWait, uiDesktopRecheckWait))
	defer cancel()
	closed, unread := s.uiDesktopClosedRead(ctx, sess, s.cfg.Now())
	switch {
	case unread && sess.backgroundWatch():
		return desktopCloseWatchEnded, backgroundWatchEndedMsg, true
	case closed || unread:
		return desktopCloseSessionEnded, "this desktop session ended", unread
	}
	return 0, "", false
}

// desktopStep folds one of an open stream's checks into its budget and closes the stream when it must end: with the
// check's own code on a refusal, and with desktopCloseUnreachable, which the viewer retries, when the budget ran
// out (a background watch keeps its own code, as every end of a watch does). It reports whether the stream ended.
// A check that ctx ended meanwhile is not folded: the stream's own end (the loop's ctx.Done arm) says why it closed.
func desktopStep(ctx context.Context, c desktopSocket, b *sessionBudget, sess uiSession, check string, code websocket.StatusCode, why string, unread bool) bool {
	if ctx.Err() != nil {
		return false
	}
	switch b.step(check, code != 0, unread) {
	case budgetSpent:
		b.end()
		if sess.backgroundWatch() {
			_ = c.Close(desktopCloseWatchEnded, backgroundWatchEndedMsg)
		} else {
			_ = c.Close(desktopCloseUnreachable, desktopUnconfirmedMsg)
		}
		return true
	case budgetRefused:
		_ = c.Close(code, why)
		return true
	}
	return false
}

// desktopRunCheck loads the session's run fresh and answers the close code and words that end its
// stream, or 0 while it may go on, and whether the answer is a read that failed (unread: the run could not be
// read, or the UI re-check answered 503). On a watch, a run that can't be read ends the view with its own code.
func (s *Server) desktopRunCheck(ctx context.Context, sess uiSession) (types.AgentRun, websocket.StatusCode, string, bool) {
	run, err := s.cfg.Store.GetRun(ctx, sess.Run)
	if err != nil {
		missing := errors.Is(err, store.ErrNotFound)
		switch {
		case sess.backgroundWatch():
			return run, desktopCloseWatchEnded, backgroundWatchEndedMsg, !missing
		case missing:
			return run, desktopCloseRunEnded, "run not found", false
		}
		return run, desktopCloseUnreachable, "run could not be read", true
	}
	if run.State != types.RunRunning || run.SandboxRef == "" || runIsKept(run) {
		return run, desktopCloseRunEnded, "run has ended; cannot open a UI app", false
	}
	if de := s.uiSessionStillAuthorized(ctx, sess, run); de != nil {
		unread := de.status == http.StatusServiceUnavailable
		if sess.backgroundWatch() {
			return run, desktopCloseWatchEnded, backgroundWatchEndedMsg, unread
		}
		return run, desktopCloseNotAuthorized, de.msg, unread
	}
	return run, 0, "", false
}

// desktopClipboardFilter is uiFilterUpgrade's clipboard filter on a VM's display: the same desktop
// copy_out and paste_in rules and the same ui.clipboard.transfer rows (direction and size, never the
// text). QEMU's VNC has no clipboard peer in the guest (no qemu-vdagent, internal/vm/qemu/args.go),
// so no cut text flows today; the filter holds the rules for when one does. viewOnly also keeps the
// viewer's input from the display. A background run's watch moves nothing but the picture, whatever the run's
// rules and the Mac's caps say, and this filter holds that independently of the helper's.
func (s *Server) desktopClipboardFilter(ctx context.Context, sess uiSession, d types.DesktopControls, viewOnly bool, rec *recording.RFBRecorder, display io.ReadWriteCloser) *rfbfilter.Conn {
	rules := rfbfilter.Rules{PasteIn: d.PasteIn == types.TransferAllowed, CopyOut: d.CopyOut == types.TransferAllowed, ViewOnly: viewOnly}
	if sess.backgroundWatch() {
		rules = rfbfilter.Rules{ViewOnly: true}
	}
	rules.Recorded = rec != nil // recordVMDisplay's recorder sits under the filter (Rules.Recorded)
	filtered := rfbfilter.Wrap(display, rules, func(ev rfbfilter.Event) { s.auditUIClipboard(sess, ev) }, func(err error) {
		slog.WarnContext(ctx, "wardynd: desktop relay closed a VM display it could not follow", "run_id", sess.Run, "err", err)
		stopRefusedRecording(rec, err)
		if errors.Is(err, rfbfilter.ErrNotRFB) {
			s.auditUISession(sess, "ui.clipboard.transfer", "", "failure", map[string]any{"app": sess.App, "reason": "not_rfb"})
		}
	})
	if s.uiDesktopSink != nil {
		filtered.SetSink(s.uiDesktopSink(sess))
	}
	return filtered
}

// rfbfilter follows RFB inside WebSocket frames, as websockify's socket carries it on the noVNC
// path. Both hops of a VM's display are raw RFB, so each chunk goes into the filter as one unmasked
// binary frame (wsFramed on the display's side, wsFramer on the viewer's) and comes out unframed.
const wsFrameHeader = 10 // the longest unmasked header: 2 bytes and a 64-bit length

func appendWSBinary(dst, p []byte) []byte {
	switch n := len(p); {
	case n < 126:
		dst = append(dst, 0x82, byte(n))
	case n <= 0xffff:
		dst = binary.BigEndian.AppendUint16(append(dst, 0x82, 126), uint16(n))
	default:
		dst = binary.BigEndian.AppendUint64(append(dst, 0x82, 127), uint64(n))
	}
	return append(dst, p...)
}

// wsFramer frames what the viewer sends.
type wsFramer struct{ w io.Writer }

func (f wsFramer) Write(p []byte) (int, error) {
	if _, err := f.w.Write(appendWSBinary(nil, p)); err != nil {
		return 0, err
	}
	return len(p), nil
}

// relayViewer hands the viewer's messages to the filter as they came: a binary message as its bytes (wsFramer), a
// text message as an empty text frame, its text never relayed, which the filter refuses (or holds and then refuses)
// as it does on a container desktop, so a recorded display's stop is marked with what was refused. NetConn's Read
// would refuse a text message itself, unseen by the filter. It returns at the first error.
func relayViewer(ctx context.Context, ws *websocket.Conn, filtered io.Writer) error {
	for {
		typ, msg, err := ws.Reader(ctx)
		if err != nil {
			return err
		}
		var dst io.Writer = wsFramer{filtered}
		if typ != websocket.MessageBinary {
			if _, err = filtered.Write([]byte{0x81, 0}); err != nil {
				return err
			}
			dst = io.Discard
		}
		if _, err = io.Copy(dst, msg); err != nil {
			return err
		}
	}
}

// viewerHijack is the viewer's ResponseWriter for websocket.Accept. The connection it hijacks reads the viewer
// through rfbfilter.ClientFrames, the bytes net/http already buffered first, so a frame the library would refuse
// with an error like a dropped connection's is named (frames.Refused).
type viewerHijack struct {
	http.ResponseWriter
	frames *rfbfilter.ClientFrames
}

// Unwrap hands the server's writer to http.ResponseController, so a deadline set on the viewer reaches the
// connection: an issuer portal's cut interrupts a blocked handshake flush through it (desktopIssuerCut).
func (v *viewerHijack) Unwrap() http.ResponseWriter { return v.ResponseWriter }

func (v *viewerHijack) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	conn, brw, err := http.NewResponseController(v.ResponseWriter).Hijack()
	if err != nil {
		return nil, nil, err
	}
	buffered, _ := brw.Reader.Peek(brw.Reader.Buffered())
	v.frames = rfbfilter.CheckClientFrames(io.MultiReader(bytes.NewReader(bytes.Clone(buffered)), conn))
	checked := checkedConn{conn, v.frames}
	brw.Reader.Reset(checked)
	return checked, brw, nil
}

// checkedConn is a hijacked connection whose reads are checked (viewerHijack).
type checkedConn struct {
	net.Conn
	r io.Reader
}

func (c checkedConn) Read(p []byte) (int, error) { return c.r.Read(p) }

// NetConn is the hijacked connection under the check, so a cut closes the transport itself (closeRawConn), not
// through a TLS close.
func (c checkedConn) NetConn() net.Conn { return c.Conn }

// wsUnframer writes the payloads of the filter's frames. They are the unmasked frames the framers
// made, re-encoded by the filter, so no mask is ever set.
type wsUnframer struct {
	w       io.Writer
	pending []byte
}

func (u *wsUnframer) Write(p []byte) (int, error) {
	u.pending = append(u.pending, p...)
	for {
		b := u.pending
		if len(b) < 2 {
			return len(p), nil
		}
		size, off := uint64(b[1]&0x7f), 2
		switch size {
		case 126:
			if len(b) < 4 {
				return len(p), nil
			}
			size, off = uint64(binary.BigEndian.Uint16(b[2:])), 4
		case 127:
			if len(b) < 10 {
				return len(p), nil
			}
			size, off = binary.BigEndian.Uint64(b[2:]), 10
		}
		if uint64(len(b)-off) < size {
			return len(p), nil
		}
		end := off + int(size)
		if end > off {
			if _, err := u.w.Write(b[off:end]); err != nil {
				return 0, err
			}
		}
		u.pending = b[end:]
	}
}

// wsFramed is the display as the filter's backend: reads come framed, writes go out unframed.
type wsFramed struct {
	raw io.ReadWriteCloser
	wsUnframer
}

func (f *wsFramed) Read(p []byte) (int, error) {
	if len(p) <= wsFrameHeader {
		return 0, io.ErrShortBuffer
	}
	n, err := f.raw.Read(p[wsFrameHeader:])
	if n == 0 {
		return 0, err
	}
	return copy(p, appendWSBinary(nil, p[wsFrameHeader:wsFrameHeader+n])), err
}

func (f *wsFramed) Close() error { return f.raw.Close() }

// desktopThaw is a desktop stream's thaw; for an issuer portal's stream (gated) it runs under a context that
// ends at its dispatch time by.
func (s *Server) desktopThaw(ctx context.Context, run types.AgentRun, sess uiSession, gated bool, by time.Time) error {
	if gated {
		var cancel context.CancelFunc
		ctx, cancel = context.WithDeadline(runner.WithStartCutoff(ctx, by), by)
		defer cancel()
	}
	return s.thawForExec(ctx, run, types.ActorHuman, sess.Principal, "presence")
}
