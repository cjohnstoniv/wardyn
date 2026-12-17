// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

// The UI-sandbox gateway's security matrix. Everything here runs in process
// against a fake Runner whose "socat" dials a real httptest backend — so the
// relay is exercised end to end (ticket → cookie → proxied request → response)
// with no sandbox, no docker and no listener.
//
// What these tests exist to prevent, in order of how bad it would be:
//   - the gateway's routes appearing on the CONSOLE origin, where relayed
//     sandbox code could read the console session
//   - a relay session obtained without redeeming a valid, owner-or-admin,
//     single-use ticket for THAT run
//   - a wardyn_* cookie or an Authorization header reaching a sandbox
//   - a sandbox setting a wardyn_* cookie in the operator's browser
//   - a port that no policy declared being relayed at all
package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	osexec "os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/auth/oidc"
	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// fakes

// uiMemStore extends the package's run fake (sshMemStore) with the two things
// the gateway needs beyond a run row: the attach-ticket table it redeems, and
// the audit tail it reads a run's EFFECTIVE policy back out of.
type uiMemStore struct {
	*sshMemStore
	mu      sync.Mutex
	tickets map[string]store.AttachTicket
	events  []types.AuditEvent
	touched bool
	touches int
}

func newUIMemStore() *uiMemStore {
	return &uiMemStore{sshMemStore: newSSHMemStore(), tickets: map[string]store.AttachTicket{}}
}

// GetSiteConfig answers an empty config: a refusal reads the site's policy_help
// for a contactless leaf, and the embedded fake has no store to ask.
func (s *uiMemStore) GetSiteConfig(context.Context) (types.SiteConfig, error) {
	return types.SiteConfig{}, nil
}

func (s *uiMemStore) MintAttachTicket(_ context.Context, token string, t store.AttachTicket, _, _ time.Time) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.tickets[token] = t
	return nil
}

// ConsumeAttachTicket burns the row on ANY redemption attempt, exactly as the
// SQL does (DELETE ... RETURNING) — so a probe against a guessed run id spends
// the ticket.
func (s *uiMemStore) ConsumeAttachTicket(_ context.Context, token string, _ time.Time) (store.AttachTicket, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	t, ok := s.tickets[token]
	delete(s.tickets, token)
	return t, ok, nil
}

// TouchRun records that the idle clock was reset — the relay must keep a run
// an operator is actively using out of the reaper's way.
func (s *uiMemStore) TouchRun(context.Context, uuid.UUID) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.touched = true
	s.touches++
	return nil
}

// dropRun makes the run unreadable — a store that cannot answer, which the
// relay must treat as "cannot verify" rather than "carry on".
func (s *uiMemStore) dropRun(id uuid.UUID) {
	s.sshMemStore.mu.Lock()
	defer s.sshMemStore.mu.Unlock()
	delete(s.sshMemStore.runs, id)
}

func (s *uiMemStore) wasTouched() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.touched
}

// touchCount is wasTouched's cardinal twin: a relayed WebSocket is ONE inbound
// request for its whole life, so "was it touched at all" cannot tell an
// open-and-idle editor apart from one the reaper is about to stop for
// keepalive strain. Only a count > 1 proves a keepalive is running.
func (s *uiMemStore) touchCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.touches
}

func (s *uiMemStore) QueryAuditEvents(_ context.Context, runID uuid.UUID, limit int) ([]types.AuditEvent, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := []types.AuditEvent{}
	for _, ev := range s.events {
		if ev.RunID != nil && *ev.RunID == runID && len(out) < limit {
			out = append(out, ev)
		}
	}
	return out, nil
}

// putEffectivePolicy seeds the run.policy.resolve envelope dispatch writes —
// the gateway's only source for which apps a run really declared.
func (s *uiMemStore) putEffectivePolicy(runID uuid.UUID, spec types.RunPolicySpec) {
	data, _ := json.Marshal(spec)
	s.mu.Lock()
	defer s.mu.Unlock()
	s.events = append(s.events, types.AuditEvent{
		ID: uuid.New(), Time: time.Now(), RunID: &runID,
		Action: "run.policy.resolve", Outcome: "success", Data: data,
	})
}

// safeRecorder is recRecorder with a mutex: ui.close is written from the
// connection's own goroutine, so an unguarded slice would race under -race.
type safeRecorder struct {
	mu     sync.Mutex
	events []types.AuditEvent
}

func (r *safeRecorder) Record(_ context.Context, ev types.AuditEvent) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.events = append(r.events, ev)
	return nil
}

// snapshot is the locked read of events a handler may still be appending to.
func (r *safeRecorder) snapshot() []types.AuditEvent {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]types.AuditEvent(nil), r.events...)
}

// hasDataValue reports whether any recorded event's Data carries key=want, and
// dataReasons lists the reasons it did carry — enough to say which arm wrote
// the row without decoding the whole event in every assertion.
func (r *safeRecorder) hasDataValue(key, want string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, ev := range r.events {
		var data map[string]any
		if json.Unmarshal(ev.Data, &data) != nil {
			continue
		}
		if s, ok := data[key].(string); ok && s == want {
			return true
		}
	}
	return false
}

func (r *safeRecorder) dataReasons() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]string, 0, len(r.events))
	for _, ev := range r.events {
		var data map[string]any
		if json.Unmarshal(ev.Data, &data) != nil {
			continue
		}
		if s, ok := data["reason"].(string); ok {
			out = append(out, ev.Action+"/"+ev.Outcome+":"+s)
		}
	}
	return strings.Join(out, " ")
}

func (r *safeRecorder) actions() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]string, 0, len(r.events))
	for _, ev := range r.events {
		out = append(out, ev.Action+"/"+ev.Outcome)
	}
	return out
}

// uiHarness is one gateway under test plus the backend its "sandbox app" runs
// on and the knobs each test needs.
type uiHarness struct {
	t        *testing.T
	srv      *Server
	store    *uiMemStore
	runner   *sshFakeRunner
	audit    *safeRecorder
	gateway  http.Handler
	backend  *httptest.Server
	run      types.AgentRun
	owner    string
	launcher int // exit code the in-sandbox launcher probe reports
	clock    *uiClock
}

// uiClock is the harness's movable clock, and it is LOCKED because the server
// reads Config.Now off goroutines the test does not own: a pooled relay
// connection's close writes the ui.close audit — whose duration_sec comes from
// cfg.Now — from whichever of net/http's read or write loop closes first. A
// test that moves time by reassigning cfg.Now, or by mutating a plain captured
// variable, therefore races that close (uiDial's closeFn, in uigateway.go).
// Set the clock once, at New, and move it through advance.
type uiClock struct {
	mu sync.Mutex
	at time.Time
}

func (c *uiClock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.at
}

func (c *uiClock) advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.at = c.at.Add(d)
}

const uiTestPort = 8080

// newUIHarness builds a RUNNING run owned by "alice" whose policy declares one
// app ("code" on 8080), a fake runner whose socat dials the backend, and the
// gateway handler.
func newUIHarness(t *testing.T, backend http.Handler) *uiHarness {
	t.Helper()
	h := &uiHarness{
		t: t, store: newUIMemStore(), runner: &sshFakeRunner{}, audit: &safeRecorder{},
		owner: "alice", backend: httptest.NewServer(backend),
		clock: &uiClock{at: time.Now()},
	}
	t.Cleanup(h.backend.Close)

	h.run = types.AgentRun{
		ID: uuid.New(), CreatedBy: h.owner, State: types.RunRunning, SandboxRef: "sandbox-1",
	}
	h.store.putRun(h.run)
	h.store.putEffectivePolicy(h.run.ID, types.RunPolicySpec{
		MinConfinementClass: types.CC2,
		UIApps:              []types.UIApp{{Name: "code", Port: uiTestPort, Path: "/ide"}},
	})

	h.runner.execFn = func(spec runner.ExecSpec) (*runner.ExecSession, error) {
		relay := spec.Argv[0]
		if len(spec.Argv) > 1 && spec.Argv[1] == "forward" {
			relay = "socat" // a VM's relay: the guest agent's forward mode
		}
		switch relay {
		case "sh": // the launcher probe
			code := h.launcher
			return &runner.ExecSession{Wait: func() (int, error) { return code, nil }}, nil
		case "socat": // the relay dial
			peer, err := net.Dial("tcp", strings.TrimPrefix(h.backend.URL, "http://"))
			if err != nil {
				return nil, err
			}
			closed := false
			return pipeExecSession(peer, &closed), nil
		}
		return nil, runner.ErrExecStreamUnsupported
	}

	key := make([]byte, 32)
	for i := range key {
		key[i] = byte(i + 1)
	}
	h.srv = New(Config{
		Store: h.store, Runner: h.runner, Audit: h.audit,
		UIListenAddr: ":8081", UIAdvertiseURL: "https://ui.example.com", UISessionKey: key,
		BaseCtx: context.Background(), Now: h.clock.now,
	})
	h.gateway = h.srv.UIGatewayHandler()
	if h.gateway == nil {
		t.Fatal("UIGatewayHandler is nil with the gateway configured")
	}
	return h
}

// ticket mints a single-use attach ticket the way POST /runs/{id}/attach-ticket
// does, for the given principal and role.
func (h *uiHarness) ticket(runID uuid.UUID, principal, role string) string {
	h.t.Helper()
	tok, err := mintAttachTicket(context.Background(), h.store, runID, types.ActorHuman, principal, role, oidc.Issue{At: time.Now()})
	if err != nil {
		h.t.Fatalf("mint ticket: %v", err)
	}
	return tok
}

// bindCookie walks the console's pre-enter fetch (#1241) for ticket, as the
// console page does, and returns the binding cookie the gateway set: the
// cookie a browser that minted the ticket holds.
func (h *uiHarness) bindCookie(ticket string) *http.Cookie {
	h.t.Helper()
	req := httptest.NewRequest(http.MethodPost, uiBindPath, strings.NewReader(url.Values{"ticket": {ticket}}.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Sec-Fetch-Site", "same-site")
	req.Header.Set("Origin", "https://console.example.com")
	rec := httptest.NewRecorder()
	h.srv.handleUIBind(rec, req)
	if rec.Code != http.StatusNoContent {
		h.t.Fatalf("bind: %d %s", rec.Code, rec.Body.String())
	}
	for _, c := range rec.Result().Cookies() {
		if strings.HasPrefix(c.Name, uiBindCookiePrefix) {
			return c
		}
	}
	h.t.Fatal("bind set no binding cookie")
	return nil
}

// bound adds the binding cookie for the ticket in v, when there is one, so the
// enter helpers below act as the browser that minted it.
func (h *uiHarness) bound(req *http.Request, v url.Values) *http.Request {
	if t := v.Get("ticket"); t != "" {
		req.AddCookie(h.bindCookie(t))
	}
	return req
}

// enter drives GET /__wardyn/enter with the given query, from the browser
// that bound its ticket, and returns the response recorder.
func (h *uiHarness) enter(q url.Values) *httptest.ResponseRecorder {
	h.t.Helper()
	req := h.bound(httptest.NewRequest(http.MethodGet, uiEnterPath+"?"+q.Encode(), nil), q)
	rec := httptest.NewRecorder()
	h.gateway.ServeHTTP(rec, req)
	return rec
}

// enterPOST drives POST /__wardyn/enter with the given values as an
// application/x-www-form-urlencoded body (the #1220 hand-off), from the
// browser that bound its ticket, and returns the response recorder.
func (h *uiHarness) enterPOST(form url.Values) *httptest.ResponseRecorder {
	h.t.Helper()
	req := h.bound(httptest.NewRequest(http.MethodPost, uiEnterPath, strings.NewReader(form.Encode())), form)
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec := httptest.NewRecorder()
	h.gateway.ServeHTTP(rec, req)
	return rec
}

// openSession runs the whole handoff and returns the relay cookie.
func (h *uiHarness) openSession() *http.Cookie {
	h.t.Helper()
	return h.openAppSession("code")
}

// openAppSession is openSession for a named app the run's policy declares.
func (h *uiHarness) openAppSession(app string) *http.Cookie {
	h.t.Helper()
	rec := h.enter(url.Values{
		"run": {h.run.ID.String()}, "app": {app},
		"ticket": {h.ticket(h.run.ID, h.owner, oidc.RoleUser)},
	})
	if rec.Code != http.StatusFound {
		h.t.Fatalf("enter: %d %s", rec.Code, rec.Body.String())
	}
	for _, c := range rec.Result().Cookies() {
		if c.Name == uiCookieName {
			return c
		}
	}
	h.t.Fatal("no relay cookie set")
	return nil
}

// relay issues one request through the gateway on the run's relay path for the
// harness's one declared app. The app segment is part of every relay path
// (uigateway_session.go) — tests that are ABOUT the path build their own.
func (h *uiHarness) relay(path string, cookie *http.Cookie, mutate func(*http.Request)) *httptest.ResponseRecorder {
	h.t.Helper()
	req := httptest.NewRequest(http.MethodGet, uiRelayPrefix(h.run.ID, "code")+path, nil)
	if cookie != nil {
		req.AddCookie(cookie)
	}
	if mutate != nil {
		mutate(req)
	}
	rec := httptest.NewRecorder()
	h.gateway.ServeHTTP(rec, req)
	return rec
}

func okBackend() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "sandbox app")
	})
}

// the gateway exists only on its own origin

// TestUIGateway_OffMeansNoHandlerAndNoHealthzBlock: empty
// WARDYN_UI_SANDBOX_LISTEN is off — no handler for cmd/wardynd to serve, and
// /healthz's ui_sandbox is null rather than a block claiming a disabled
// feature.
func TestUIGateway_OffMeansNoHandlerAndNoHealthzBlock(t *testing.T) {
	srv := New(Config{})
	if h := srv.UIGatewayHandler(); h != nil {
		t.Fatal("UIGatewayHandler returned a handler with the gateway disabled")
	}
	if srv.uiSandboxHealthz() != nil {
		t.Fatal("ui_sandbox healthz block present with the gateway disabled")
	}
	// A listen address without a signing key must ALSO stay off: a relay cookie
	// that cannot be signed must never be issued.
	if New(Config{UIListenAddr: ":8081"}).UIGatewayHandler() != nil {
		t.Fatal("gateway enabled with no session key")
	}
}

// TestUIGateway_HealthzPublishesEnterTemplate: the console gets exactly one
// field to build its Open link from, on the gateway's own origin.
func TestUIGateway_HealthzPublishesEnterTemplate(t *testing.T) {
	h := newUIHarness(t, okBackend())
	block := h.srv.uiSandboxHealthz()
	tmpl, _ := block["enter_url_template"].(string)
	for _, want := range []string{"https://ui.example.com", uiEnterPath, "{run}", "{app}", "{ticket}"} {
		if !strings.Contains(tmpl, want) {
			t.Fatalf("enter_url_template %q missing %q", tmpl, want)
		}
	}
	if block["host_mode"] != false {
		t.Fatalf("host_mode = %v, want false without an origin template", block["host_mode"])
	}
	// enter_post_url (#1220): the same base with NO query string at all — the
	// console POSTs run/app/ticket as form fields against it instead.
	postURL, _ := block["enter_post_url"].(string)
	if strings.Contains(postURL, "?") {
		t.Fatalf("enter_post_url %q carries a query string, want none", postURL)
	}
	if !strings.HasSuffix(tmpl, "?run={run}&app={app}&ticket={ticket}") || strings.TrimSuffix(tmpl, "?run={run}&app={app}&ticket={ticket}") != postURL {
		t.Fatalf("enter_post_url %q is not enter_url_template %q with the query stripped", postURL, tmpl)
	}
}

// TestUIGateway_ConsoleOriginHasNoRelayRoutes is the origin-separation test: a
// relayed page is the sandbox's own code, so if these paths answered on the
// console router, that code would run on the console origin.
func TestUIGateway_ConsoleOriginHasNoRelayRoutes(t *testing.T) {
	h := newUIHarness(t, okBackend())
	for _, path := range []string{
		uiEnterPath + "?run=" + h.run.ID.String() + "&app=code",
		uiRunPrefix + h.run.ID.String() + "/ide",
	} {
		rec := httptest.NewRecorder()
		panicFails(t, h.srv.Handler()).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		if rec.Code != http.StatusNotFound {
			t.Fatalf("console router answered %s with %d, want 404", path, rec.Code)
		}
	}
}

// enter: the ticket is the only way in

// TestUIGateway_EnterRejectsBadTickets covers every way a ticket can fail to
// authorize: absent, garbage, already used, and minted for another run. All
// refuse identically — there is no fallback auth on this listener and no
// oracle to distinguish the cases.
func TestUIGateway_EnterRejectsBadTickets(t *testing.T) {
	h := newUIHarness(t, okBackend())
	used := h.ticket(h.run.ID, h.owner, oidc.RoleUser)
	if rec := h.enter(url.Values{"run": {h.run.ID.String()}, "app": {"code"}, "ticket": {used}}); rec.Code != http.StatusFound {
		t.Fatalf("first redemption: %d", rec.Code)
	}
	otherRun := types.AgentRun{ID: uuid.New(), CreatedBy: h.owner, State: types.RunRunning, SandboxRef: "sandbox-2"}
	h.store.putRun(otherRun)

	cases := map[string]url.Values{
		"no ticket":                     {"run": {h.run.ID.String()}, "app": {"code"}},
		"garbage ticket":                {"run": {h.run.ID.String()}, "app": {"code"}, "ticket": {"deadbeef"}},
		"reused ticket":                 {"run": {h.run.ID.String()}, "app": {"code"}, "ticket": {used}},
		"ticket minted for another run": {"run": {otherRun.ID.String()}, "app": {"code"}, "ticket": {h.ticket(h.run.ID, h.owner, oidc.RoleUser)}},
	}
	for name, q := range cases {
		t.Run(name, func(t *testing.T) {
			if rec := h.enter(q); rec.Code != http.StatusForbidden {
				t.Fatalf("got %d %s, want 403", rec.Code, rec.Body.String())
			}
		})
	}
}

// TestUIGateway_TicketInvalidReasonIsPinned covers a garbage ticket string,
// which hits the SAME shared "invalid, expired, or already-used" refusal
// TestUIGateway_EnterRejectsBadTickets exercises. Asserts the LITERAL wire
// value, not the Go const.
func TestUIGateway_TicketInvalidReasonIsPinned(t *testing.T) {
	h := newUIHarness(t, okBackend())
	rec := h.enter(url.Values{"run": {h.run.ID.String()}, "app": {"code"}, "ticket": {"deadbeef"}})
	if rec.Code != http.StatusForbidden {
		t.Fatalf("status = %d, want 403 (body %s)", rec.Code, rec.Body.String())
	}
	if got := errorReason(rec); got != "ui_gateway_ticket_invalid" {
		t.Errorf("reason = %q, want the literal %q", got, "ui_gateway_ticket_invalid")
	}
}

// TestUIGateway_UnboundTicketIsByteIdenticalToGarbageTicket covers
// uiEnterCommon's uiTicketBound check ("not bound to this browser"), which
// is DELIBERATELY byte-identical to its consumeAttachTicket ok==false arm
// ("garbage/expired/already-used") a few lines later — a probe must not
// tell an unbound-but-real ticket from one that never existed.
// TestUIGateway_TicketInvalidReasonIsPinned above pins the SHARED value both
// carry, but blanking either site's own reason argument alone still passes
// the rest of the suite: only a body comparison catches that. A REAL,
// freshly-minted ticket sent with no binding cookie at all (bypassing
// uiHarness.enter's own h.bound, which binds whatever ticket string it is
// given, garbage included) reaches uiTicketBound's refusal; the existing
// "garbage ticket" string reaches consumeAttachTicket's.
func TestUIGateway_UnboundTicketIsByteIdenticalToGarbageTicket(t *testing.T) {
	h := newUIHarness(t, okBackend())
	real := h.ticket(h.run.ID, h.owner, oidc.RoleUser)
	q := url.Values{"run": {h.run.ID.String()}, "app": {"code"}, "ticket": {real}}
	unboundReq := httptest.NewRequest(http.MethodGet, uiEnterPath+"?"+q.Encode(), nil) // no bind cookie
	unbound := httptest.NewRecorder()
	h.gateway.ServeHTTP(unbound, unboundReq)

	garbage := h.enter(url.Values{"run": {h.run.ID.String()}, "app": {"code"}, "ticket": {"deadbeef"}})

	if unbound.Code != http.StatusForbidden || garbage.Code != http.StatusForbidden {
		t.Fatalf("status = unbound %d, garbage %d; want both 403", unbound.Code, garbage.Code)
	}
	if unbound.Body.String() != garbage.Body.String() {
		t.Errorf("bodies differ — an existence oracle: unbound %s, garbage %s", unbound.Body.String(), garbage.Body.String())
	}
	if got := errorReason(unbound); got != "ui_gateway_ticket_invalid" {
		t.Errorf("unbound-ticket reason = %q, want the literal %q", got, "ui_gateway_ticket_invalid")
	}
}

// TestUIGateway_EnterRejectsNonOwnerTicket: a member CAN hold a ticket for a run
// they own — the gateway re-checks the ticket's stamped principal/role against
// the freshly loaded run, exactly as the attach WebSocket does, because this
// lane runs no auth middleware at all. A super admin's ticket for someone
// else's run is refused too (#1476), with a 403 naming why; on a run with no
// personal owner it is admitted.
func TestUIGateway_EnterRejectsNonOwnerTicket(t *testing.T) {
	h := newUIHarness(t, okBackend())
	rec := h.enter(url.Values{
		"run": {h.run.ID.String()}, "app": {"code"},
		"ticket": {h.ticket(h.run.ID, "mallory", oidc.RoleUser)},
	})
	if rec.Code != http.StatusForbidden {
		t.Fatalf("non-owner ticket: %d %s", rec.Code, rec.Body.String())
	}
	rec = h.enter(url.Values{
		"run": {h.run.ID.String()}, "app": {"code"},
		"ticket": {h.ticket(h.run.ID, "root", oidc.RoleAdmin)},
	})
	if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), `"reason":"run_owner_only"`) ||
		!strings.Contains(rec.Body.String(), "only the person who started this run can open it interactively") {
		t.Fatalf("admin ticket for a person's run: %d %s, want 403 run_owner_only", rec.Code, rec.Body.String())
	}
	if cs := setUICookies(rec); len(cs) != 0 {
		t.Fatalf("a refused admin ticket set a relay cookie: %+v", cs)
	}
	if rows := h.audit.auditRows("authz.denied", "denied"); len(rows) != 1 || !strings.Contains(string(rows[0].Data), "run_owner_only") {
		t.Fatalf("authz.denied rows = %+v, want one run_owner_only", rows)
	}
	owned := h.run
	owned.OperatorOwned = true
	h.store.putRun(owned)
	rec = h.enter(url.Values{
		"run": {h.run.ID.String()}, "app": {"code"},
		"ticket": {h.ticket(h.run.ID, "root", oidc.RoleAdmin)},
	})
	if rec.Code != http.StatusFound {
		t.Fatalf("admin ticket for an operator-owned run: %d %s", rec.Code, rec.Body.String())
	}
}

// TestUIGateway_EnterRequiresDeclaredApp: the relay serves ONLY a port the
// run's effective policy declared. An undeclared name is refused naming the
// field, and a run whose policy declares nothing has no apps at all.
func TestUIGateway_EnterRequiresDeclaredApp(t *testing.T) {
	h := newUIHarness(t, okBackend())
	rec := h.enter(url.Values{
		"run": {h.run.ID.String()}, "app": {"secretsrv"},
		"ticket": {h.ticket(h.run.ID, h.owner, oidc.RoleUser)},
	})
	if rec.Code != http.StatusForbidden {
		t.Fatalf("undeclared app: %d", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), "ui_apps") {
		t.Fatalf("refusal does not name the policy field: %s", rec.Body.String())
	}

	// A run with no run.policy.resolve envelope at all (never dispatched, or
	// the audit store unavailable) must fail closed the same way.
	bare := types.AgentRun{ID: uuid.New(), CreatedBy: h.owner, State: types.RunRunning, SandboxRef: "sandbox-3"}
	h.store.putRun(bare)
	rec = h.enter(url.Values{
		"run": {bare.ID.String()}, "app": {"code"},
		"ticket": {h.ticket(bare.ID, h.owner, oidc.RoleUser)},
	})
	if rec.Code != http.StatusForbidden {
		t.Fatalf("run with no effective policy: %d", rec.Code)
	}
}

// TestUIGateway_EnterRequiresRunningRun: a stopped run has no sandbox to relay
// into, and a valid ticket must not paper over that.
func TestUIGateway_EnterRequiresRunningRun(t *testing.T) {
	h := newUIHarness(t, okBackend())
	stopped := h.run
	stopped.State = types.RunStopped
	h.store.putRun(stopped)
	rec := h.enter(url.Values{
		"run": {h.run.ID.String()}, "app": {"code"},
		"ticket": {h.ticket(h.run.ID, h.owner, oidc.RoleUser)},
	})
	if rec.Code != http.StatusConflict {
		t.Fatalf("stopped run: %d %s", rec.Code, rec.Body.String())
	}
}

// TestUIGateway_EnterRefusesAKeptRun: a run the lease ended is RUNNING with
// its agent stopped, so /enter must refuse it with a plain 409 rather than
// minting a cookie and redirecting into a relay that dies on its first dial
// (matching the attach gates' TestAttach_RefusesAKeptRun).
func TestUIGateway_EnterRefusesAKeptRun(t *testing.T) {
	h := newUIHarness(t, okBackend())
	kept := h.run
	endedAt := time.Now()
	kept.LostAt, kept.LostReason = &endedAt, types.LostEnded
	h.store.putRun(kept)

	rec := h.enter(url.Values{
		"run": {h.run.ID.String()}, "app": {"code"},
		"ticket": {h.ticket(h.run.ID, h.owner, oidc.RoleUser)},
	})
	if rec.Code != http.StatusConflict {
		t.Fatalf("kept run: %d %s", rec.Code, rec.Body.String())
	}
	for _, c := range rec.Result().Cookies() {
		if c.Name == uiCookieName {
			t.Fatal("a kept run must not get a relay cookie")
		}
	}
}

// TestUIGateway_RelayRefusesAKeptRun: the per-connection dial gate re-checks
// the run on EVERY new connection (not just at enter), so a session opened
// before the run ended must stop working once it is kept, the same as a
// stopped run.
func TestUIGateway_RelayRefusesAKeptRun(t *testing.T) {
	h := newUIHarness(t, okBackend())
	good := h.openSession()

	kept := h.run
	endedAt := time.Now()
	kept.LostAt, kept.LostReason = &endedAt, types.LostEnded
	h.store.putRun(kept)

	if rec := h.relay("/ide", good, nil); rec.Code != http.StatusConflict {
		t.Fatalf("kept run: %d %s, want 409", rec.Code, rec.Body.String())
	}
}

// TestUIGateway_EnterSetsRunScopedCookie pins the cookie's attributes. Path
// scoping is the control that stops one run's page from making the browser
// attach another run's session on a shared origin — and, since the path names
// the APP too, what lets a run's two declared apps hold a session each instead
// of the second one replacing the first; HttpOnly stops relayed script from
// reading it at all.
func TestUIGateway_EnterSetsRunScopedCookie(t *testing.T) {
	h := newUIHarness(t, okBackend())
	rec := h.enter(url.Values{
		"run": {h.run.ID.String()}, "app": {"code"},
		"ticket": {h.ticket(h.run.ID, h.owner, oidc.RoleUser)},
	})
	if rec.Code != http.StatusFound {
		t.Fatalf("enter: %d %s", rec.Code, rec.Body.String())
	}
	if got, want := rec.Header().Get("Location"), uiRunPrefix+h.run.ID.String()+"/code/ide"; got != want {
		t.Fatalf("Location %q, want %q (the app's declared path)", got, want)
	}
	if rec.Header().Get("Referrer-Policy") != "no-referrer" {
		t.Fatal("enter response leaks a referrer (the URL carries a ticket)")
	}
	var c *http.Cookie
	for _, got := range rec.Result().Cookies() {
		if got.Name == uiCookieName {
			c = got
		}
	}
	if c == nil {
		t.Fatal("no relay cookie")
	}
	if c.Path != uiRunPrefix+h.run.ID.String()+"/code/" {
		t.Fatalf("cookie path %q is not scoped to this run's app", c.Path)
	}
	if !c.HttpOnly || c.SameSite != http.SameSiteLaxMode {
		t.Fatalf("cookie flags: HttpOnly=%v SameSite=%v", c.HttpOnly, c.SameSite)
	}
}

// TestUIGateway_HostModeBindsEnterToTheRunsOrigin: with a per-run origin
// template, an enter served on any other host is refused — otherwise one run's
// cookie would be minted on another run's origin, undoing the isolation the
// template exists to provide.
func TestUIGateway_HostModeBindsEnterToTheRunsOrigin(t *testing.T) {
	h := newUIHarness(t, okBackend())
	h.srv.cfg.UIOriginTemplate = "https://run-{run}.ui.example.com"
	q := url.Values{
		"run": {h.run.ID.String()}, "app": {"code"},
		"ticket": {h.ticket(h.run.ID, h.owner, oidc.RoleUser)},
	}
	req := h.bound(httptest.NewRequest(http.MethodGet, uiEnterPath+"?"+q.Encode(), nil), q)
	req.Host = "run-" + uuid.New().String() + ".ui.example.com"
	rec := httptest.NewRecorder()
	h.gateway.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("enter on another run's host: %d %s", rec.Code, rec.Body.String())
	}

	q.Set("ticket", h.ticket(h.run.ID, h.owner, oidc.RoleUser))
	req = h.bound(httptest.NewRequest(http.MethodGet, uiEnterPath+"?"+q.Encode(), nil), q)
	req.Host = "run-" + h.run.ID.String() + ".ui.example.com"
	rec = httptest.NewRecorder()
	h.gateway.ServeHTTP(rec, req)
	if rec.Code != http.StatusFound {
		t.Fatalf("enter on the run's own host: %d %s", rec.Code, rec.Body.String())
	}
}

// enter: the POST hand-off (#1220) — the same path, reached a different way

// TestUIGateway_EnterPOST_ValidTicketSetsCookieAnd303 is POST's success case:
// 303 (not GET's 302 — a POST redirect must not be silently replayed as a GET
// against the relay path) plus the same relay cookie GET sets.
func TestUIGateway_EnterPOST_ValidTicketSetsCookieAnd303(t *testing.T) {
	h := newUIHarness(t, okBackend())
	rec := h.enterPOST(url.Values{
		"run": {h.run.ID.String()}, "app": {"code"},
		"ticket": {h.ticket(h.run.ID, h.owner, oidc.RoleUser)},
	})
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("POST enter: %d %s, want 303", rec.Code, rec.Body.String())
	}
	if got, want := rec.Header().Get("Location"), uiRunPrefix+h.run.ID.String()+"/code/ide"; got != want {
		t.Fatalf("Location %q, want %q", got, want)
	}
	var cookie *http.Cookie
	for _, c := range rec.Result().Cookies() {
		if c.Name == uiCookieName {
			cookie = c
		}
	}
	if cookie == nil {
		t.Fatal("POST enter set no relay cookie")
	}
}

// TestUIGateway_EnterPOST_RejectsBadTicketsSameAsGET mirrors
// TestUIGateway_EnterRejectsBadTickets exactly, through POST: absent, garbage,
// already-used and minted-for-another-run tickets all refuse with the SAME
// 403 GET gives, because uiEnterCommon is the one path both methods run.
func TestUIGateway_EnterPOST_RejectsBadTicketsSameAsGET(t *testing.T) {
	h := newUIHarness(t, okBackend())
	used := h.ticket(h.run.ID, h.owner, oidc.RoleUser)
	if rec := h.enterPOST(url.Values{"run": {h.run.ID.String()}, "app": {"code"}, "ticket": {used}}); rec.Code != http.StatusSeeOther {
		t.Fatalf("first redemption: %d", rec.Code)
	}
	otherRun := types.AgentRun{ID: uuid.New(), CreatedBy: h.owner, State: types.RunRunning, SandboxRef: "sandbox-2"}
	h.store.putRun(otherRun)

	cases := map[string]url.Values{
		"no ticket":                     {"run": {h.run.ID.String()}, "app": {"code"}},
		"garbage ticket":                {"run": {h.run.ID.String()}, "app": {"code"}, "ticket": {"deadbeef"}},
		"reused ticket":                 {"run": {h.run.ID.String()}, "app": {"code"}, "ticket": {used}},
		"ticket minted for another run": {"run": {otherRun.ID.String()}, "app": {"code"}, "ticket": {h.ticket(h.run.ID, h.owner, oidc.RoleUser)}},
	}
	for name, form := range cases {
		t.Run(name, func(t *testing.T) {
			if rec := h.enterPOST(form); rec.Code != http.StatusForbidden {
				t.Fatalf("got %d %s, want 403", rec.Code, rec.Body.String())
			}
		})
	}
	if !h.audit.hasDataValue("reason", "invalid, expired, or already-used ticket") {
		t.Fatalf("no ui.authorize/denied audit row for a bad POST ticket: %s", h.audit.dataReasons())
	}
}

// TestUIGateway_EnterPOST_WrongHostRefused: the host-mode wrong-host refusal
// (uiRunOrigin) holds on POST exactly as it does on GET.
func TestUIGateway_EnterPOST_WrongHostRefused(t *testing.T) {
	h := newUIHarness(t, okBackend())
	h.srv.cfg.UIOriginTemplate = "https://run-{run}.ui.example.com"
	form := url.Values{
		"run": {h.run.ID.String()}, "app": {"code"},
		"ticket": {h.ticket(h.run.ID, h.owner, oidc.RoleUser)},
	}
	req := h.bound(httptest.NewRequest(http.MethodPost, uiEnterPath, strings.NewReader(form.Encode())), form)
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Host = "run-" + uuid.New().String() + ".ui.example.com"
	rec := httptest.NewRecorder()
	h.gateway.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("POST enter on another run's host: %d %s", rec.Code, rec.Body.String())
	}
}

// TestUIGateway_EnterPOST_RefusesAKeptRun mirrors
// TestUIGateway_EnterRefusesAKeptRun: a run the lease ended is RUNNING with
// its agent stopped, and POST must not paper over that either.
func TestUIGateway_EnterPOST_RefusesAKeptRun(t *testing.T) {
	h := newUIHarness(t, okBackend())
	kept := h.run
	endedAt := time.Now()
	kept.LostAt, kept.LostReason = &endedAt, types.LostEnded
	h.store.putRun(kept)

	rec := h.enterPOST(url.Values{
		"run": {h.run.ID.String()}, "app": {"code"},
		"ticket": {h.ticket(h.run.ID, h.owner, oidc.RoleUser)},
	})
	if rec.Code != http.StatusConflict {
		t.Fatalf("kept run: %d %s", rec.Code, rec.Body.String())
	}
}

// TestUIGateway_EnterPOST_TicketInQueryIsRefused is the no-mixed-mode rule: a
// ticket in the query string on a POST is refused BEFORE any ticket lookup —
// proven by redeeming the same ticket successfully right after, which would
// fail if the refused request had already consumed it. Covers a bare
// `?ticket=<T>`, an empty `?ticket=` with none in the form, and (review F1)
// `?ticket=&ticket=<T>` — the query check has to test for the KEY's presence
// (url.Values.Has), not a non-empty first VALUE (url.Values.Get), or a form
// ticket riding alongside an empty query one would slip through as valid.
func TestUIGateway_EnterPOST_TicketInQueryIsRefused(t *testing.T) {
	h := newUIHarness(t, okBackend())

	t.Run("bare query ticket", func(t *testing.T) {
		ticket := h.ticket(h.run.ID, h.owner, oidc.RoleUser)
		form := url.Values{"run": {h.run.ID.String()}, "app": {"code"}}
		req := httptest.NewRequest(http.MethodPost, uiEnterPath+"?ticket="+ticket, strings.NewReader(form.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		rec := httptest.NewRecorder()
		h.gateway.ServeHTTP(rec, req)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("ticket in query on POST: %d %s, want 400", rec.Code, rec.Body.String())
		}
		rec2 := h.enterPOST(url.Values{"run": {h.run.ID.String()}, "app": {"code"}, "ticket": {ticket}})
		if rec2.Code != http.StatusSeeOther {
			t.Fatalf("ticket unusable after the refused mixed-mode attempt: %d %s", rec2.Code, rec2.Body.String())
		}
	})

	t.Run("empty query ticket, none in the form", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodPost, uiEnterPath+"?ticket=", strings.NewReader(url.Values{
			"run": {h.run.ID.String()}, "app": {"code"},
		}.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		rec := httptest.NewRecorder()
		h.gateway.ServeHTTP(rec, req)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("empty query ticket: %d %s, want 400", rec.Code, rec.Body.String())
		}
	})

	t.Run("empty query ticket alongside a valid form one", func(t *testing.T) {
		ticket := h.ticket(h.run.ID, h.owner, oidc.RoleUser)
		form := url.Values{"run": {h.run.ID.String()}, "app": {"code"}, "ticket": {ticket}}
		req := httptest.NewRequest(http.MethodPost, uiEnterPath+"?ticket=", strings.NewReader(form.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		rec := httptest.NewRecorder()
		h.gateway.ServeHTTP(rec, req)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("empty query ticket + valid form ticket: %d %s, want 400 (Get(\"ticket\")!=\"\" would wrongly let this through)", rec.Code, rec.Body.String())
		}
		rec2 := h.enterPOST(url.Values{"run": {h.run.ID.String()}, "app": {"code"}, "ticket": {ticket}})
		if rec2.Code != http.StatusSeeOther {
			t.Fatalf("ticket unusable after the refused mixed-mode attempt: %d %s", rec2.Code, rec2.Body.String())
		}
	})
}

// TestUIGateway_EnterPOST_OversizeBodyRefused pins the body bound (review F3,
// mutation M4): dropping http.MaxBytesReader survives the rest of this suite
// silently, because nothing else sends a body anywhere near the 4KB cap.
// Without the bound, ParseForm falls back to its own 10MB default — a much
// larger unauthenticated read per request than this endpoint needs.
func TestUIGateway_EnterPOST_OversizeBodyRefused(t *testing.T) {
	h := newUIHarness(t, okBackend())
	ticket := h.ticket(h.run.ID, h.owner, oidc.RoleUser)
	form := url.Values{"run": {h.run.ID.String()}, "app": {"code"}, "ticket": {ticket}}
	oversize := form.Encode() + "&pad=" + strings.Repeat("x", int(maxUIEnterFormBytes))
	req := httptest.NewRequest(http.MethodPost, uiEnterPath, strings.NewReader(oversize))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec := httptest.NewRecorder()
	h.gateway.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("oversize body: %d %s, want 400", rec.Code, rec.Body.String())
	}
	// The oversized request must never have gotten far enough to consume the
	// ticket it carried.
	rec2 := h.enterPOST(url.Values{"run": {h.run.ID.String()}, "app": {"code"}, "ticket": {ticket}})
	if rec2.Code != http.StatusSeeOther {
		t.Fatalf("ticket unusable after the oversize-body refusal: %d %s", rec2.Code, rec2.Body.String())
	}
}

// TestUIGateway_EnterPOST_QueryRunAppNeverOverridesTheForm pins the OTHER half
// of "the form is the only source of truth" (review F3, mutations M3/M3b): a
// query run/app must never override the form's, whether or not a ticket is
// also present in the query, and a run/app ONLY in the query is not read at
// all. r.PostForm is what makes this hold: r.Form merges the query in, and
// only lets the body's values win where the body has the key (body values
// come first in r.Form), so a query-only run/app would be read from it.
func TestUIGateway_EnterPOST_QueryRunAppNeverOverridesTheForm(t *testing.T) {
	h := newUIHarness(t, okBackend())
	otherRun := types.AgentRun{ID: uuid.New(), CreatedBy: h.owner, State: types.RunRunning, SandboxRef: "sandbox-2"}
	h.store.putRun(otherRun)

	form := url.Values{
		"run": {h.run.ID.String()}, "app": {"code"},
		"ticket": {h.ticket(h.run.ID, h.owner, oidc.RoleUser)},
	}
	req := h.bound(httptest.NewRequest(http.MethodPost, uiEnterPath+"?run="+otherRun.ID.String()+"&app=evil", strings.NewReader(form.Encode())), form)
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec := httptest.NewRecorder()
	h.gateway.ServeHTTP(rec, req)
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("form vs query run/app: %d %s, want 303 (the form wins)", rec.Code, rec.Body.String())
	}
	if got, want := rec.Header().Get("Location"), uiRunPrefix+h.run.ID.String()+"/code/ide"; got != want {
		t.Fatalf("Location %q, want %q — the FORM's run, not the query's", got, want)
	}

	t.Run("run and app only in the query", func(t *testing.T) {
		ticketOnly := url.Values{"ticket": {h.ticket(h.run.ID, h.owner, oidc.RoleUser)}}
		req := h.bound(httptest.NewRequest(http.MethodPost, uiEnterPath+"?run="+h.run.ID.String()+"&app=code", strings.NewReader(ticketOnly.Encode())), ticketOnly)
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		rec := httptest.NewRecorder()
		h.gateway.ServeHTTP(rec, req)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("query-only run/app: %d %s, want 400", rec.Code, rec.Body.String())
		}
		full := url.Values{"run": {h.run.ID.String()}, "app": {"code"}, "ticket": ticketOnly["ticket"]}
		if rec := h.enterPOST(full); rec.Code != http.StatusSeeOther {
			t.Fatalf("ticket unusable after the query-only refusal: %d %s", rec.Code, rec.Body.String())
		}
	})
}

// TestUIGateway_EnterPOST_TicketNeverAppearsInLocationOrRelayRequest is the
// issue's core proof: the ticket value lands in neither the 303's Location nor
// the request line the relay dials into the sandbox with.
func TestUIGateway_EnterPOST_TicketNeverAppearsInLocationOrRelayRequest(t *testing.T) {
	var gotRequestLine string
	h := newUIHarness(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotRequestLine = r.Method + " " + r.URL.String()
		_, _ = io.WriteString(w, "sandbox app")
	}))
	ticket := h.ticket(h.run.ID, h.owner, oidc.RoleUser)
	rec := h.enterPOST(url.Values{"run": {h.run.ID.String()}, "app": {"code"}, "ticket": {ticket}})
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("enter: %d %s", rec.Code, rec.Body.String())
	}
	if loc := rec.Header().Get("Location"); strings.Contains(loc, ticket) {
		t.Fatalf("Location leaks the ticket: %s", loc)
	}
	var cookie *http.Cookie
	for _, c := range rec.Result().Cookies() {
		if c.Name == uiCookieName {
			cookie = c
		}
	}
	if cookie == nil {
		t.Fatal("no relay cookie")
	}
	if relayRec := h.relay("/ide", cookie, nil); relayRec.Code != http.StatusOK {
		t.Fatalf("relay: %d %s", relayRec.Code, relayRec.Body.String())
	}
	if strings.Contains(gotRequestLine, ticket) {
		t.Fatalf("relay request line leaks the ticket: %s", gotRequestLine)
	}
}

// relay: the cookie is the only credential

// TestUIGateway_RelayRequiresAValidSessionForThisRun: no cookie, a forged one,
// an expired one, and another run's cookie all fail — and none of them fall
// through to any console credential.
func TestUIGateway_RelayRequiresAValidSessionForThisRun(t *testing.T) {
	h := newUIHarness(t, okBackend())
	good := h.openSession()

	forged := *good
	flipped := []byte(good.Value)
	flipped[0] ^= 0xff
	forged.Value = string(flipped)

	expired := &http.Cookie{Name: uiCookieName, Value: h.srv.encodeUISession(uiSession{
		Run: h.run.ID, App: "code", Port: uiTestPort, Principal: h.owner,
		Expires: time.Now().Add(-time.Minute).Unix(),
	})}
	otherRun := &http.Cookie{Name: uiCookieName, Value: h.srv.encodeUISession(uiSession{
		Run: uuid.New(), App: "code", Port: uiTestPort, Principal: h.owner,
		Expires: time.Now().Add(time.Hour).Unix(),
	})}

	for name, c := range map[string]*http.Cookie{
		"no cookie":            nil,
		"forged signature":     &forged,
		"expired session":      expired,
		"another run's cookie": otherRun,
	} {
		t.Run(name, func(t *testing.T) {
			if rec := h.relay("/ide", c, nil); rec.Code != http.StatusForbidden {
				t.Fatalf("got %d %s, want 403", rec.Code, rec.Body.String())
			}
		})
	}

	// The bearer token that authenticates the CONSOLE must not authenticate
	// here: this listener has exactly one mechanism.
	rec := h.relay("/ide", nil, func(r *http.Request) { r.Header.Set("Authorization", "Bearer admin-token") })
	if rec.Code != http.StatusForbidden {
		t.Fatalf("bearer token accepted on the relay: %d", rec.Code)
	}

	if rec := h.relay("/ide", good, nil); rec.Code != http.StatusOK {
		t.Fatalf("valid session: %d %s", rec.Code, rec.Body.String())
	}
}

// TestUIGateway_RelayStripsWardynCredentialsInbound: cookies are not
// port-scoped, so a browser hands EVERY wardyn_* cookie for the hostname to a
// request bound for sandbox-authored code. They must come off, along with
// Authorization and any ?ticket — while an app's OWN cookies pass through
// untouched (the app has to be usable).
func TestUIGateway_RelayStripsWardynCredentialsInbound(t *testing.T) {
	seen := make(chan *http.Request, 1)
	h := newUIHarness(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen <- r.Clone(context.Background())
		_, _ = io.WriteString(w, "ok")
	}))
	cookie := h.openSession()

	rec := h.relay("/ide?ticket=leaked&folder=/work", cookie, func(r *http.Request) {
		r.Header.Set("Authorization", "Bearer console-admin-token")
		r.Header.Set("Proxy-Authorization", "Basic x")
		r.AddCookie(&http.Cookie{Name: "wardyn_session", Value: "console-session"})
		r.AddCookie(&http.Cookie{Name: "app_theme", Value: "dark"})
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("relay: %d %s", rec.Code, rec.Body.String())
	}
	got := <-seen
	if got.Header.Get("Authorization") != "" || got.Header.Get("Proxy-Authorization") != "" {
		t.Fatalf("credential headers reached the sandbox: %v", got.Header)
	}
	for _, c := range got.Cookies() {
		if strings.HasPrefix(strings.ToLower(c.Name), uiCookiePrefix) {
			t.Fatalf("wardyn cookie %q reached the sandbox", c.Name)
		}
	}
	if _, err := got.Cookie("app_theme"); err != nil {
		t.Fatalf("the app's own cookie was stripped too: %v", err)
	}
	if got.URL.Query().Has("ticket") {
		t.Fatalf("?ticket reached the sandbox: %s", got.URL.RawQuery)
	}
	if got.URL.Query().Get("folder") != "/work" {
		t.Fatalf("the app's own query was mangled: %s", got.URL.RawQuery)
	}
	if got.URL.Path != "/ide" {
		t.Fatalf("upstream path %q, want the /r/<run>/<app> prefix removed", got.URL.Path)
	}
	if got.Header.Get("X-Forwarded-For") != "" {
		t.Fatal("the operator's address was forwarded into the sandbox")
	}
}

// TestUIGateway_RelayGivesTheAppItsOwnOrigin: the app is sent a loopback Host, so a request from its own
// page, whose Origin is the gateway's, reaches it with its own origin, as an app that checks Origin against
// Host (code-server's workbench WebSocket) needs. A foreign Origin reaches it as it came.
func TestUIGateway_RelayGivesTheAppItsOwnOrigin(t *testing.T) {
	seen := make(chan *http.Request, 1)
	h := newUIHarness(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen <- r.Clone(context.Background())
		_, _ = io.WriteString(w, "ok")
	}))
	cookie := h.openSession()
	const own = "own" // the app's own origin, http://<the Host it is sent>
	for _, tc := range []struct{ name, origin, want string }{
		{"own page", "https://ui.example.com", own},
		{"own page, host in another case", "https://UI.example.com", own},
		{"foreign page", "https://evil.example", "https://evil.example"},
		{"own host by another scheme", "http://ui.example.com", "http://ui.example.com"},
		{"own host on another port", "https://ui.example.com:8443", "https://ui.example.com:8443"},
		{"null", "null", "null"},
		{"no Origin", "", ""},
	} {
		rec := h.relay("/", cookie, func(r *http.Request) {
			r.Host = "ui.example.com" // the advertised gateway (UIAdvertiseURL)
			if tc.origin != "" {
				r.Header.Set("Origin", tc.origin)
			}
		})
		if rec.Code != http.StatusOK {
			t.Fatalf("%s: relay %d %s", tc.name, rec.Code, rec.Body.String())
		}
		got := <-seen
		want := tc.want
		if want == own {
			want = "http://" + got.Host
		}
		if o := got.Header.Get("Origin"); o != want {
			t.Fatalf("%s: the app saw Origin %q (Host %q), want %q", tc.name, o, got.Host, want)
		}
	}
}

// TestUIGateway_RelayGivesTheAppItsOwnOriginInHostMode: the same rewrite in host mode, where the gateway is
// reached on the run's own host and the scheme comes from the origin template, not the advertised URL (https
// in the harness). The template's scheme on the run's host is the app's own origin, and a missing Origin reaches
// the app as it came. The other scheme and another run's host never reach it: they are cross-site in host mode.
func TestUIGateway_RelayGivesTheAppItsOwnOriginInHostMode(t *testing.T) {
	for _, scheme := range []string{"http", "https"} {
		t.Run(scheme, func(t *testing.T) {
			seen := make(chan *http.Request, 1)
			h := newUIHarness(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				seen <- r.Clone(context.Background())
				_, _ = io.WriteString(w, "ok")
			}))
			cookie := h.openSession() // enter on the path-mode gateway; host mode is switched on for the relay below
			h.srv.cfg.UIOriginTemplate = scheme + "://run-{run}.ui.example.com"
			host := "run-" + h.run.ID.String() + ".ui.example.com"
			otherScheme := map[string]string{"http": "https", "https": "http"}[scheme]
			otherRun := scheme + "://run-" + uuid.NewString() + ".ui.example.com"
			const own = "own" // the app's own origin, http://<the Host it is sent>
			for _, tc := range []struct{ name, origin, want string }{
				{"own page", scheme + "://" + host, own},
				{"own page, host in another case", scheme + "://" + strings.ToUpper(host), own},
				{"no Origin", "", ""},
			} {
				rec := h.relay("/", cookie, func(r *http.Request) {
					r.Host = host
					if tc.origin != "" {
						r.Header.Set("Origin", tc.origin)
					}
				})
				if rec.Code != http.StatusOK {
					t.Fatalf("%s: relay %d %s", tc.name, rec.Code, rec.Body.String())
				}
				got := <-seen
				want := tc.want
				if want == own {
					want = "http://" + got.Host
				}
				if o := got.Header.Get("Origin"); o != want {
					t.Fatalf("%s: the app saw Origin %q (Host %q), want %q", tc.name, o, got.Host, want)
				}
			}
			for name, origin := range map[string]string{
				"own host by the other scheme": otherScheme + "://" + host,
				"another run's host":           otherRun,
			} {
				rec := h.relay("/", cookie, func(r *http.Request) {
					r.Host = host
					r.Header.Set("Origin", origin)
				})
				if rec.Code != http.StatusForbidden || respondedReason(t, rec) != reasonUIGatewayCrossSite {
					t.Fatalf("%s: relay %d %s, want 403 %s", name, rec.Code, rec.Body.String(), reasonUIGatewayCrossSite)
				}
			}
			if len(seen) != 0 {
				t.Fatal("a cross-site request reached the app")
			}
		})
	}
}

// TestUIGateway_OwnOriginSchemeSource: the scheme an Origin must carry to be the app's own is the origin
// template's in host mode (on the run's host) and the advertised URL's in path mode. With neither, or
// either one scheme-less, it is http (or never matches), so an https page is not the app's own: the case
// boot warns about.
func TestUIGateway_OwnOriginSchemeSource(t *testing.T) {
	runID := uuid.New()
	for _, tc := range []struct {
		name, template, advertise, host, origin string
		want                                    bool
	}{
		{"host mode, template scheme and run host", "https://run-{run}.ui.example.com", "", "run-" + runID.String() + ".ui.example.com", "https://run-" + runID.String() + ".ui.example.com", true},
		{"host mode, template wins over the advertised URL", "https://run-{run}.ui.example.com", "http://ui.example.com", "run-" + runID.String() + ".ui.example.com", "https://run-" + runID.String() + ".ui.example.com", true},
		{"host mode, another scheme", "https://run-{run}.ui.example.com", "", "run-" + runID.String() + ".ui.example.com", "http://run-" + runID.String() + ".ui.example.com", false},
		{"host mode, another run's host", "https://run-{run}.ui.example.com", "", "run-" + runID.String() + ".ui.example.com", "https://run-" + uuid.NewString() + ".ui.example.com", false},
		{"path mode, advertised scheme", "", "https://ui.example.com", "ui.example.com", "https://ui.example.com", true},
		{"path mode, no advertised URL is http", "", "", "ui.example.com", "http://ui.example.com", true},
		{"path mode, no advertised URL, https page", "", "", "ui.example.com", "https://ui.example.com", false},
		{"scheme-less template", "run-{run}.ui.example.com", "", "run-" + runID.String() + ".ui.example.com", "https://run-" + runID.String() + ".ui.example.com", false},
	} {
		srv := New(Config{UIOriginTemplate: tc.template, UIAdvertiseURL: tc.advertise})
		r := httptest.NewRequest(http.MethodGet, "/", nil)
		r.Host = tc.host
		r.Header.Set("Origin", tc.origin)
		if got := srv.uiOwnOrigin(r); got != tc.want {
			t.Errorf("%s: uiOwnOrigin(Host %q, Origin %q) = %v, want %v", tc.name, tc.host, tc.origin, got, tc.want)
		}
	}
}

// TestUIGateway_RelayKeepsNonConformingAppCookies: the inbound strip is a
// pass-through for everything that is not a wardyn_* credential, INCLUDING a
// cookie net/http's own parser refuses to read. Rebuilding the header from
// out.Cookies() silently ate those (a value with a space, a comma, a quote),
// so an app whose session cookie was not RFC-6265-clean simply stopped working
// through the gateway — with no error anywhere to say why.
func TestUIGateway_RelayKeepsNonConformingAppCookies(t *testing.T) {
	seen := make(chan *http.Request, 1)
	h := newUIHarness(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen <- r.Clone(context.Background())
		_, _ = io.WriteString(w, "ok")
	}))
	cookie := h.openSession()

	// Appended raw (keeping the relay session cookie the harness just added):
	// AddCookie would sanitize the value before it ever hit the wire.
	rec := h.relay("/ide", cookie, func(r *http.Request) {
		r.Header.Set("Cookie", r.Header.Get("Cookie")+`; wardyn_session=console-session; legacy="a b"; app_theme=dark`)
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("relay: %d %s", rec.Code, rec.Body.String())
	}
	got := (<-seen).Header.Get("Cookie")
	if !strings.Contains(got, `legacy="a b"`) {
		t.Fatalf("upstream Cookie = %q, want the app's non-conforming cookie preserved", got)
	}
	if !strings.Contains(got, "app_theme=dark") {
		t.Fatalf("upstream Cookie = %q, want the app's other cookie preserved", got)
	}
	if strings.Contains(strings.ToLower(got), uiCookiePrefix) {
		t.Fatalf("upstream Cookie = %q, want every wardyn_* name stripped", got)
	}
}

// TestUIGateway_RelayDropsSandboxWardynCookiesOutbound: cookie tossing. An app
// in the sandbox that could set (or clear) wardyn_ui_sess — or the console's
// session cookie on a shared host — would be mounting an authentication
// attack, not a rendering quirk.
func TestUIGateway_RelayDropsSandboxWardynCookiesOutbound(t *testing.T) {
	h := newUIHarness(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Add("Set-Cookie", "wardyn_ui_sess=attacker-chosen; Path=/")
		w.Header().Add("Set-Cookie", "WARDYN_session=attacker-chosen; Path=/")
		w.Header().Add("Set-Cookie", "app_theme=dark; Path=/")
		_, _ = io.WriteString(w, "ok")
	}))
	rec := h.relay("/ide", h.openSession(), nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("relay: %d", rec.Code)
	}
	for _, sc := range rec.Header().Values("Set-Cookie") {
		if strings.HasPrefix(strings.ToLower(sc), uiCookiePrefix) {
			t.Fatalf("sandbox set a wardyn cookie in the browser: %q", sc)
		}
	}
	if len(rec.Header().Values("Set-Cookie")) != 1 {
		t.Fatalf("app cookies: %v — the app's own Set-Cookie must survive", rec.Header().Values("Set-Cookie"))
	}
}

// launcher

// TestUIGateway_MissingLauncherIs502WithTheFrozenMessage: the BYOI case an
// operator actually hits. The body is a frozen string the console prints
// verbatim (docs/design/ui-sandboxes-prompt.md §7) — changing it silently
// breaks that contract, so it is asserted byte for byte.
func TestUIGateway_MissingLauncherIs502WithTheFrozenMessage(t *testing.T) {
	h := newUIHarness(t, okBackend())
	cookie := h.openSession()
	h.launcher = 3 // the probe found no executable at the convention path

	rec := h.relay("/ide", cookie, nil)
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("got %d %s, want 502", rec.Code, rec.Body.String())
	}
	var body struct {
		Error string `json:"error"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode error body: %v", err)
	}
	if want := "no UI launcher in this image: /usr/local/bin/wardyn-ui-code not found"; body.Error != want {
		t.Fatalf("error body:\n got %q\nwant %q", body.Error, want)
	}
}

// TestUIGateway_ApplicationRunNotListeningIs502WithTheStartupCommandMessage: an
// application run has no launcher to blame (#1994), so when the probe finds
// nothing listening after its wait (exit 6) the 502 says what the gateway
// knows: the startup command exited or has not started yet, is not restarted,
// and its output is in the run's terminal. Byte for byte, like the frozen
// missing-launcher string above, which a non-application run still gets.
func TestUIGateway_ApplicationRunNotListeningIs502WithTheStartupCommandMessage(t *testing.T) {
	h := newUIHarness(t, okBackend())
	cookie := h.openSession()
	h.launcher = 6 // no launcher, nothing listening, WARDYN_APPLICATION_RUN=1 in the sandbox

	rec := h.relay("/ide", cookie, nil)
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("got %d %s, want 502", rec.Code, rec.Body.String())
	}
	var body struct {
		Error string `json:"error"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode error body: %v", err)
	}
	want := "Nothing is listening on port 8080 yet. If the app's startup command has exited, " +
		"it isn't restarted; its output is in the run's terminal."
	if body.Error != want {
		t.Fatalf("error body:\n got %q\nwant %q", body.Error, want)
	}
}

// TestUIGateway_ProbeNamesAnApplicationRun runs the probe under a real sh with a
// socat that never connects: after the wait, a sandbox whose env says
// WARDYN_APPLICATION_RUN=1 answers 6 and any other answers the missing-launcher 3.
func TestUIGateway_ProbeNamesAnApplicationRun(t *testing.T) {
	sh, err := osexec.LookPath("sh")
	if err != nil {
		t.Skip("no sh on this host")
	}
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "socat"), []byte("#!/bin/sh\nexit 1\n"), 0o755); err != nil { //nolint:gosec // test fixture
		t.Fatal(err)
	}
	run := func(env ...string) int {
		cmd := osexec.Command(sh, "-c", uiLauncherScriptFor("", filepath.Join(dir, "no-launcher"), 3000, 1))
		cmd.Env = append(append(os.Environ(), "PATH="+dir+string(os.PathListSeparator)+os.Getenv("PATH"), "WARDYN_APPLICATION_RUN="), env...)
		var ee *osexec.ExitError
		if err := cmd.Run(); errors.As(err, &ee) {
			return ee.ExitCode()
		} else if err != nil {
			t.Fatalf("run probe: %v", err)
		}
		return 0
	}
	if got := run("WARDYN_APPLICATION_RUN=1"); got != 6 {
		t.Fatalf("application run: probe exit %d, want 6", got)
	}
	if got := run(); got != 3 {
		t.Fatalf("other run: probe exit %d, want 3 (the frozen missing-launcher answer)", got)
	}
}

// TestUIGateway_LaunchIsAudited: exit 5 means the probe actually STARTED the
// app (exit 0 means it was already listening), which is the only case that has
// anything to record — ui.start names an app that was launched, never one that
// was merely reached.
func TestUIGateway_LaunchIsAudited(t *testing.T) {
	h := newUIHarness(t, okBackend())
	cookie := h.openSession()
	h.launcher = 5
	if rec := h.relay("/ide", cookie, nil); rec.Code != http.StatusOK {
		t.Fatalf("relay: %d %s", rec.Code, rec.Body.String())
	}
	if got := strings.Join(h.audit.actions(), " "); !strings.Contains(got, "ui.start/success") {
		t.Fatalf("audit %q missing ui.start/success", got)
	}
}

// TestUIGateway_LauncherTimeoutIs502: the launcher ran but nothing opened the
// port — a clean 502 naming the port and the wait, never a hung request.
func TestUIGateway_LauncherTimeoutIs502(t *testing.T) {
	h := newUIHarness(t, okBackend())
	cookie := h.openSession()
	h.launcher = 4
	rec := h.relay("/ide", cookie, nil)
	if rec.Code != http.StatusBadGateway || !strings.Contains(rec.Body.String(), "127.0.0.1:8080") {
		t.Fatalf("got %d %s", rec.Code, rec.Body.String())
	}
}

// TestUIGateway_LauncherScriptShape pins the three exit codes the Go side
// interprets, and that the probe runs BEFORE any launch (an app already
// listening must never be started twice).
func TestUIGateway_LauncherScriptShape(t *testing.T) {
	script := uiLauncherScriptFor("", "/usr/local/bin/wardyn-ui-code", 8080, 0)
	probeAt := strings.Index(script, "socat")
	launchAt := strings.Index(script, `"$b" >/dev/null`)
	if probeAt < 0 || launchAt < 0 || probeAt > launchAt {
		t.Fatalf("probe must precede launch:\n%s", script)
	}
	for _, want := range []string{"exit 3", "exit 4", "exit 5", `[ -x "$b" ]`} {
		if !strings.Contains(script, want) {
			t.Fatalf("script missing %q:\n%s", want, script)
		}
	}
}

// TestUILauncherScriptPassesPort: the launcher is started with the declared port in WARDYN_UI_PORT (#3397), for every
// machine kind, and the port it is given is the one the probe checks.
func TestUILauncherScriptPassesPort(t *testing.T) {
	for _, kind := range []types.MachineKind{"", types.MachineContainer, types.MachineLinuxVM, types.MachineMacOSVM} {
		script := uiLauncherScriptFor(kind, "/usr/local/bin/wardyn-ui-novnc", 7000, 0)
		if !strings.Contains(script, "p=7000\n") {
			t.Errorf("%q: the script does not set p to the declared port:\n%s", kind, script)
		}
		if n := strings.Count(script, `WARDYN_UI_PORT="$p" "$b" >/dev/null 2>&1 </dev/null &`); n != 1 {
			t.Errorf("%q: %d launches pass WARDYN_UI_PORT=\"$p\", want 1:\n%s", kind, n, script)
		}
		if n := strings.Count(script, `"$b"`); n != 2 {
			t.Errorf("%q: %d uses of the launcher path, want the -x test and the one launch:\n%s", kind, n, script)
		}
	}
}

// TestUIGateway_SeededAppIsWaitedFor runs the probe under a real sh with a fake
// socat on PATH: the port opens on the third probe and the image has no
// launcher. A seeded run's startup command is bringing its own app up (#1994),
// so the wait answers 0 (listening, nothing started); with no wait it is the
// missing-launcher 3 at once, as before.
func TestUIGateway_SeededAppIsWaitedFor(t *testing.T) {
	sh, err := osexec.LookPath("sh")
	if err != nil {
		t.Skip("no sh on this host")
	}
	dir := t.TempDir()
	socat := "#!/bin/sh\nn=$(cat \"" + dir + "/n\" 2>/dev/null || echo 0)\nn=$((n+1))\necho $n >\"" + dir + "/n\"\n[ $n -ge 3 ]\n"
	if err := os.WriteFile(filepath.Join(dir, "socat"), []byte(socat), 0o755); err != nil {
		t.Fatal(err)
	}
	run := func(seedPolls int) int {
		_ = os.Remove(filepath.Join(dir, "n"))
		cmd := osexec.Command(sh, "-c", uiLauncherScriptFor("", filepath.Join(dir, "no-launcher"), 3000, seedPolls))
		cmd.Env = append(os.Environ(), "PATH="+dir+string(os.PathListSeparator)+os.Getenv("PATH"))
		err := cmd.Run()
		var ee *osexec.ExitError
		if errors.As(err, &ee) {
			return ee.ExitCode()
		}
		if err != nil {
			t.Fatalf("run probe: %v", err)
		}
		return 0
	}
	if got := run(4); got != 0 {
		t.Fatalf("seeded probe exit %d, want 0: the app came up on the third probe", got)
	}
	if got := run(0); got != 3 {
		t.Fatalf("unseeded probe exit %d, want 3: no launcher and no wait", got)
	}
}

// TestUIGateway_SeedDecidesTheWait: only a run whose boot seed starts something
// waits for its port; a run with no seed is told about the launcher at once.
func TestUIGateway_SeedDecidesTheWait(t *testing.T) {
	for _, tc := range []struct {
		name string
		seed string
		want string
	}{
		{"startup command", "npm run dev", fmt.Sprintf(`-lt %d ]`, uiEnsureWaitSecs*2)},
		{"no seed", "", `-lt 0 ]`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newUIHarness(t, okBackend())
			h.run.Interactive, h.run.Task = true, tc.seed
			h.store.putRun(h.run)
			var script string
			next := h.runner.execFn
			h.runner.execFn = func(spec runner.ExecSpec) (*runner.ExecSession, error) {
				if spec.Argv[0] == "sh" {
					script = spec.Argv[2]
				}
				return next(spec)
			}
			if rec := h.relay("/ide", h.openSession(), nil); rec.Code != http.StatusOK {
				t.Fatalf("relay: %d %s", rec.Code, rec.Body.String())
			}
			if want := "if ! [ -x \"$b\" ]; then\n  [ \"${WARDYN_INTERACTIVE_START:-}\" = agent ] && exit 3\n  i=0\n  while [ \"$i\" " + tc.want; !strings.Contains(script, want) {
				t.Fatalf("a missing launcher's wait should read %q:\n%s", want, script)
			}
		})
	}
}

// bounds

// TestUIGateway_PerRunConnectionCap: every relay connection is a live exec in
// the sandbox, so the count is bounded per run and slots come back on close.
func TestUIGateway_PerRunConnectionCap(t *testing.T) {
	h := newUIHarness(t, okBackend())
	runID := h.run.ID
	releases := make([]func(), 0, maxUIConnsPerRun)
	for i := range maxUIConnsPerRun {
		release, ok := h.srv.acquireUIConn(runID)
		if !ok {
			t.Fatalf("slot %d refused below the cap", i)
		}
		releases = append(releases, release)
	}
	if _, ok := h.srv.acquireUIConn(runID); ok {
		t.Fatalf("slot %d granted above the cap of %d", maxUIConnsPerRun+1, maxUIConnsPerRun)
	}
	// A different run is unaffected — the bound is per run, not global.
	if _, ok := h.srv.acquireUIConn(uuid.New()); !ok {
		t.Fatal("another run's first slot refused")
	}
	releases[0]()
	releases[0]() // idempotent: net/http closes a conn from both loops
	if _, ok := h.srv.acquireUIConn(runID); !ok {
		t.Fatal("released slot was not returned")
	}
}

// TestUIGateway_ConcurrentRequestsWaitForAPooledConnection: one page load over HTTP/2 keeps more
// requests in flight than the per-run cap. The ones past it wait for a pooled connection instead of
// dialing into the cap's 503, and no more than the cap are ever open.
func TestUIGateway_ConcurrentRequestsWaitForAPooledConnection(t *testing.T) {
	var mu sync.Mutex
	var inFlight, most int
	h := newUIHarness(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		mu.Lock()
		inFlight++
		most = max(most, inFlight)
		mu.Unlock()
		defer func() { mu.Lock(); inFlight--; mu.Unlock() }()
		time.Sleep(200 * time.Millisecond)
		_, _ = io.WriteString(w, "sandbox app")
	}))
	cookie := h.openSession()
	const requests = maxUIConnsPerRun + 4
	codes := make(chan int, requests)
	var wg sync.WaitGroup
	for range requests {
		wg.Add(1)
		go func() {
			defer wg.Done()
			codes <- h.relay("/ide", cookie, nil).Code
		}()
	}
	wg.Wait()
	close(codes)
	for code := range codes {
		if code != http.StatusOK {
			t.Fatalf("a concurrent request answered %d, want every one 200", code)
		}
	}
	if most > maxUIConnsPerRun {
		t.Errorf("%d requests reached the sandbox at once, want at most the cap of %d", most, maxUIConnsPerRun)
	}
}

// TestUIGateway_RelayTouchesTheRun: a human reading code in an editor is not
// idle. The touch is debounced (one per window), like every other keepalive.
func TestUIGateway_RelayTouchesTheRun(t *testing.T) {
	h := newUIHarness(t, okBackend())
	cookie := h.openSession()
	if rec := h.relay("/ide", cookie, nil); rec.Code != http.StatusOK {
		t.Fatalf("relay: %d", rec.Code)
	}
	if !h.store.wasTouched() {
		t.Fatal("a relayed request did not reset the run's idle clock")
	}
}

// audit

// TestUIGateway_AuditsAuthAndSessionWithoutContent: the ui.* actions record
// THAT a human opened an app, never what they did in it — and they are
// deliberately not session.attach, which would put a relay session in the
// recording picker as if a recording existed.
func TestUIGateway_AuditsAuthAndSessionWithoutContent(t *testing.T) {
	h := newUIHarness(t, okBackend())
	cookie := h.openSession()
	if rec := h.relay("/ide", cookie, nil); rec.Code != http.StatusOK {
		t.Fatalf("relay: %d", rec.Code)
	}
	h.enter(url.Values{"run": {h.run.ID.String()}, "app": {"code"}, "ticket": {"bogus"}})

	got := strings.Join(h.audit.actions(), " ")
	for _, want := range []string{"ui.authorize/success", "ui.authorize/denied", "ui.open/success"} {
		if !strings.Contains(got, want) {
			t.Fatalf("audit %q missing %q", got, want)
		}
	}
	if strings.Contains(got, "session.attach") {
		t.Fatalf("a relay session was audited as an attach: %q", got)
	}
}

// session cookie

// TestUIGateway_SessionCookieIsSignedAndBounded: the cookie is the whole
// credential, so a flipped byte, a swapped key, or a passed expiry must all
// fail to decode.
func TestUIGateway_SessionCookieIsSignedAndBounded(t *testing.T) {
	h := newUIHarness(t, okBackend())
	now := time.Now()
	sess := uiSession{Run: h.run.ID, App: "code", Port: uiTestPort, Principal: "alice",
		Expires: now.Add(time.Hour).Unix(), IssuedAt: now.Unix(), AuthorizedAt: now.Unix()}
	value := h.srv.encodeUISession(sess)

	req := func(v string) *http.Request {
		r := httptest.NewRequest(http.MethodGet, "/", nil)
		r.AddCookie(&http.Cookie{Name: uiCookieName, Value: v})
		return r
	}
	if got, ok := h.srv.decodeUISession(req(value), now); !ok || got.Run != sess.Run || got.Port != sess.Port {
		t.Fatalf("round trip failed: %+v ok=%v", got, ok)
	}
	if _, ok := h.srv.decodeUISession(req(value), now.Add(2*time.Hour)); ok {
		t.Fatal("expired session accepted")
	}
	tampered := []byte(value)
	tampered[0] ^= 0xff
	if _, ok := h.srv.decodeUISession(req(string(tampered)), now); ok {
		t.Fatal("tampered payload accepted")
	}
	other := New(Config{UIListenAddr: ":8081", UISessionKey: make([]byte, 32)})
	if _, ok := other.decodeUISession(req(value), now); ok {
		t.Fatal("a cookie signed under another key was accepted")
	}
}

// TestUIGateway_TicketRefusalsAreRateBounded: the refusals that happen before any ticket
// proves who is asking (a ticket that does not resolve, one with no binding cookie, an enter on the
// wrong host) write their ui.authorize/denied row only within the shared auth-failure burst, and the
// drops are counted in wardyn_auth_failed_suppressed_total. The harness clock is not advanced.
func TestUIGateway_TicketRefusalsAreRateBounded(t *testing.T) {
	const probes = 20
	for name, probe := range map[string]func(h *uiHarness){
		"invalid ticket": func(h *uiHarness) {
			h.enter(url.Values{"run": {h.run.ID.String()}, "app": {"code"}, "ticket": {"deadbeef"}})
		},
		"ticket not bound": func(h *uiHarness) {
			q := url.Values{"run": {h.run.ID.String()}, "app": {"code"}, "ticket": {"deadbeef"}}
			h.gateway.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, uiEnterPath+"?"+q.Encode(), nil))
		},
		"wrong host": func(h *uiHarness) {
			q := url.Values{"run": {h.run.ID.String()}, "app": {"code"}, "ticket": {"deadbeef"}}
			req := h.bound(httptest.NewRequest(http.MethodGet, uiEnterPath+"?"+q.Encode(), nil), q)
			req.Host = "run-" + uuid.New().String() + ".ui.example.com"
			h.gateway.ServeHTTP(httptest.NewRecorder(), req)
		},
	} {
		t.Run(name, func(t *testing.T) {
			h := newUIHarness(t, okBackend())
			if name == "wrong host" {
				h.srv.cfg.UIOriginTemplate = "https://run-{run}.ui.example.com"
			}
			for range probes {
				probe(h)
			}
			rows := 0
			h.audit.mu.Lock()
			for _, ev := range h.audit.events {
				if ev.Action == "ui.authorize" && ev.Outcome == "denied" {
					rows++
				}
			}
			h.audit.mu.Unlock()
			if rows != int(authFailedBurst) {
				t.Errorf("%d refusals wrote %d ui.authorize/denied rows, want the burst of %d", probes, rows, int(authFailedBurst))
			}
			h.srv.metrics.mu.Lock()
			suppressed := h.srv.metrics.authFailedSuppressed
			h.srv.metrics.mu.Unlock()
			if want := int64(probes - int(authFailedBurst)); suppressed != want {
				t.Errorf("wardyn_auth_failed_suppressed_total = %d, want %d", suppressed, want)
			}
		})
	}
}
