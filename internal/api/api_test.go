// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	gooidctest "github.com/coreos/go-oidc/v3/oidc/oidctest"
	"github.com/go-chi/chi/v5/middleware"
	"github.com/google/uuid"
	"golang.org/x/oauth2"

	"github.com/cjohnstoniv/wardyn/internal/approval"
	"github.com/cjohnstoniv/wardyn/internal/auth/oidc"
	"github.com/cjohnstoniv/wardyn/internal/broker"
	"github.com/cjohnstoniv/wardyn/internal/identity"
	"github.com/cjohnstoniv/wardyn/internal/identity/embedded"
	"github.com/cjohnstoniv/wardyn/internal/identity/identitytest"
	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/runner/substrate"
	"github.com/cjohnstoniv/wardyn/internal/runnerwire"
	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
	"github.com/cjohnstoniv/wardyn/internal/version"
)

const adminToken = "test-admin-token"

// fakes

// recRecorder's mutex exists for the detached create-run launch: it records
// audit rows after the 201, while the test is already reading.
type recRecorder struct {
	mu     sync.Mutex
	events []types.AuditEvent
}

func (r *recRecorder) Record(_ context.Context, ev types.AuditEvent) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.events = append(r.events, ev)
	return nil
}

// snapshot is the locked read of events a launch may still be appending to.
func (r *recRecorder) snapshot() []types.AuditEvent {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]types.AuditEvent(nil), r.events...)
}

// waitForRecAudit polls for the run's action/outcome row, which POST /runs'
// detached launch writes after the response.
func waitForRecAudit(t *testing.T, r *recRecorder, runID uuid.UUID, action, outcome string) *types.AuditEvent {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if ev := findAudit(r.snapshot(), runID, action, outcome); ev != nil {
			return ev
		}
		time.Sleep(2 * time.Millisecond)
	}
	t.Fatalf("no %s/%s row for run %s after 5s; events=%s", action, outcome, runID, auditDump(r.snapshot(), runID))
	return nil
}

type fakeApprovals struct {
	// mu guards every field: the completion watcher's goroutine calls
	// CancelForRun while a test polls cancelledCalls(), and -race sees it.
	mu         sync.Mutex
	requested  []types.ApprovalRequest
	byID       map[uuid.UUID]types.ApprovalRequest
	decideErr  error
	requestErr error
	listErr    error
	cancelErr  error
	cancelled  []cancelCall
	expireErr  error
	expired    []uuid.UUID
	countErr   error
	// countForRun, when > 0, is what CountForRun answers regardless of the map —
	// the per-run cap is 4096 rows and seeding them all would prove nothing the
	// forced count does not.
	countForRun int
}

func newFakeApprovals() *fakeApprovals {
	return &fakeApprovals{byID: map[uuid.UUID]types.ApprovalRequest{}}
}

func (f *fakeApprovals) Request(ctx context.Context, req types.ApprovalRequest) (types.ApprovalRequest, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.requestErr != nil {
		return types.ApprovalRequest{}, f.requestErr
	}
	if req.ID == uuid.Nil {
		req.ID = uuid.New()
	}
	req.State = types.ApprovalPending
	// STAMPED, as approval.RequestApproval stamps it. Left unset, every
	// generation check that compares a login run's created_at against this
	// (the credential re-auth's I6) passed VACUOUSLY: any real timestamp is
	// after the zero time, so a sign-in from before the request answered it.
	if req.RequestedAt.IsZero() {
		req.RequestedAt = time.Now().UTC()
	}
	// The partial unique index, modelled (migration 0022
	// approvals_pending_noncred_uniq: one PENDING row per (run_id, kind,
	// requested_scope) for every kind but `credential`, which 0064 notes now
	// covers credential_reauth too).
	//
	// Without it this double would let N concurrent raises for one run each
	// insert a row, because approval.RequestApproval's dedup is a
	// list-then-insert with a real race window between the two — which the
	// database closes. Every api-level concurrency assertion of the form "N
	// callers, one question" would then be decided by goroutine scheduling:
	// passing most runs and failing some, proving nothing either way.
	//
	// Returning the WINNER rather than an error is also what the store+FSM pair
	// does end to end: store.PG.CreateApproval maps the 23505 to
	// ErrDuplicatePending and approval.RequestApproval re-reads and returns the
	// existing row. This is the SERVICE double, so it models that pair's
	// observable answer. The mapping itself is pinned a layer down
	// (internal/approval's TestRequestApproval_DuplicatePending..., and
	// internal/store's PG-gated concurrent-raise test against the real index).
	for _, ap := range f.byID {
		if ap.State == types.ApprovalPending && ap.RunID == req.RunID && ap.Kind == req.Kind &&
			string(ap.RequestedScope) == string(req.RequestedScope) {
			return ap, nil
		}
	}
	// The store's Azure DevOps request cap (store.WithADOHoldAdmissionCap), modelled: an insert alone is counted.
	if limit, ok := store.ADOHoldCapOf(ctx); ok && adoHoldCount(f.byID) >= limit {
		return types.ApprovalRequest{}, store.ErrApprovalADOHoldCap
	}
	f.requested = append(f.requested, req)
	f.byID[req.ID] = req
	return req, nil
}

// adoHoldCount is how many Azure DevOps escalation and consent requests rows holds, in any state: what
// store.WithADOHoldAdmissionCap counts.
func adoHoldCount(rows map[uuid.UUID]types.ApprovalRequest) int {
	n := 0
	for _, ap := range rows {
		_, esc := adoEscalationScope(ap)
		_, con := adoConsentScope(ap)
		if esc || con {
			n++
		}
	}
	return n
}

func (f *fakeApprovals) Decide(_ context.Context, id uuid.UUID, byType types.ActorType, decision types.ApprovalDecision) (types.ApprovalRequest, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.decideErr != nil {
		return types.ApprovalRequest{}, f.decideErr
	}
	// The store contract approval.Decide relays: an unknown id is not found and a row that is no
	// longer PENDING (decided, cancelled, expired) is refused, so a second decision cannot
	// silently flip it. A seed that leaves State empty stands for PENDING (the store never holds
	// an empty state), so tests that seed only the fields they read keep deciding.
	ap, ok := f.byID[id]
	if !ok {
		return types.ApprovalRequest{}, store.ErrNotFound
	}
	if ap.State != "" && ap.State != types.ApprovalPending {
		return types.ApprovalRequest{}, approval.ErrAlreadyDecided
	}
	now := time.Now().UTC()
	ap.DecidedAt = &now
	ap.State = decision.State
	ap.DecidedBy = decision.DecidedBy
	ap.Reason = decision.Reason
	ap.DecisionScope = decision.Scope
	ap.DecisionExpiresAt = decision.ExpiresAt
	f.byID[id] = ap
	return ap, nil
}

func (f *fakeApprovals) Get(_ context.Context, id uuid.UUID) (types.ApprovalRequest, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	ap, ok := f.byID[id]
	if !ok {
		return types.ApprovalRequest{}, errStoreNotFound
	}
	return ap, nil
}

func (f *fakeApprovals) List(_ context.Context, _ types.ApprovalState) ([]types.ApprovalRequest, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.listErr != nil {
		return nil, f.listErr
	}
	out := make([]types.ApprovalRequest, 0, len(f.byID))
	for _, ap := range f.byID {
		out = append(out, ap)
	}
	return out, nil
}

// CancelForRun mirrors approval.CancelForRun over the map: only PENDING rows of
// THIS run move, and cancelled records what the handler passed so a test can
// assert the reason the terminal transition supplied.
func (f *fakeApprovals) CancelForRun(_ context.Context, runID uuid.UUID, reason string) (map[string]int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.cancelErr != nil {
		return nil, f.cancelErr
	}
	n := 0
	byKind := map[string]int{}
	for id, ap := range f.byID {
		if ap.RunID != runID || ap.State != types.ApprovalPending {
			continue
		}
		ap.State = types.ApprovalCancelled
		ap.DecidedBy, ap.Reason = "system", reason
		f.byID[id] = ap
		n++
		byKind[approval.TallyKey(ap)]++
	}
	if n > 0 {
		f.cancelled = append(f.cancelled, cancelCall{RunID: runID, Reason: reason, Count: n})
	}
	return byKind, nil
}

// ExpireOne mirrors approval.ExpireOne over the map: PENDING moves to EXPIRED
// and is recorded; a row already decided is left as it is and answers
// ErrAlreadyDecided, as the real FSM does; an absent one is a no-op.
func (f *fakeApprovals) ExpireOne(_ context.Context, id uuid.UUID, _, _ string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.expireErr != nil {
		return f.expireErr
	}
	ap, ok := f.byID[id]
	if !ok {
		return nil
	}
	if ap.State != types.ApprovalPending {
		return approval.ErrAlreadyDecided
	}
	ap.State = types.ApprovalExpired
	ap.DecidedBy = "system"
	f.byID[id] = ap
	f.expired = append(f.expired, id)
	return nil
}

// expiredCalls returns a snapshot of what ExpireOne moved, under the lock.
func (f *fakeApprovals) expiredCalls() []uuid.UUID {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]uuid.UUID(nil), f.expired...)
}

// CountForRun counts this run's rows in any state (the per-run approval cap reads it).
// cancelledCalls returns a snapshot of what CancelForRun recorded, under the
// lock — the watcher test polls this from the test goroutine.
func (f *fakeApprovals) cancelledCalls() []cancelCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]cancelCall(nil), f.cancelled...)
}

// Rejoin is approval.Rejoin over the map: only a PENDING row of runID and kind is stamped.
func (f *fakeApprovals) Rejoin(_ context.Context, id, runID uuid.UUID, kind types.ApprovalKind) (types.ApprovalRequest, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	a, ok := f.byID[id]
	if !ok || a.RunID != runID || a.Kind != kind || a.State != types.ApprovalPending {
		return types.ApprovalRequest{}, false, nil
	}
	now := time.Now().UTC()
	a.LastRejoinedAt = &now
	f.byID[id] = a
	return a, true, nil
}

func (f *fakeApprovals) CountForRun(_ context.Context, runID uuid.UUID) (int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.countErr != nil {
		return 0, f.countErr
	}
	if f.countForRun > 0 {
		return f.countForRun, nil // a test forcing the cap without seeding 4096 rows
	}
	n := 0
	for _, ap := range f.byID {
		if ap.RunID == runID && !isMCPSandboxRow(ap) {
			n++
		}
	}
	return n, nil
}

func (f *fakeApprovals) CountForMCPSandbox(_ context.Context, runID uuid.UUID, key string) (int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.countErr != nil {
		return 0, f.countErr
	}
	n := 0
	for _, ap := range f.byID {
		if ap.RunID == runID && isMCPSandboxRow(ap) && mcpSandboxKeyOf(ap) == key {
			n++
		}
	}
	return n, nil
}

// cancelCall is one CancelForRun that actually moved rows (the emitting case).
type cancelCall struct {
	RunID  uuid.UUID
	Reason string
	Count  int
}

// errStoreNotFound mirrors store.ErrNotFound semantics for the fake (the
// handlers branch on store.ErrNotFound; the fake approval Get path is only used
// by internal handlers that compare run ownership, not the not-found mapping).
var errStoreNotFound = errors.New("store: not found")

// fakeBroker is shared by every request a harness serves, and concurrent
// creates each revoke their own run, so its writes hold mu (the real broker
// keeps no state between calls).
type fakeBroker struct {
	mu       sync.Mutex
	minted   broker.Minted
	mintErr  error
	revoked  []uuid.UUID
	lastCall *identity.Claims
}

func (b *fakeBroker) MintForGrant(_ context.Context, caller *identity.Claims, _ uuid.UUID) (broker.Minted, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.lastCall = caller
	if b.mintErr != nil {
		return broker.Minted{}, b.mintErr
	}
	return b.minted, nil
}

func (b *fakeBroker) RevokeRun(_ context.Context, runID uuid.UUID) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.revoked = append(b.revoked, runID)
	return nil
}

// test harness

type harness struct {
	srv       *Server
	idp       *embedded.Provider
	approvals *fakeApprovals
	broker    *fakeBroker
	audit     *recRecorder
	// baseCtx is every harness server's BaseCtx, cancelled when the test ends,
	// so detached work waiting on it (a stored capture's post-grace sign-in
	// kill, ssotoken.go) stops with its test instead of firing into the next.
	baseCtx context.Context
}

func newHarness(t *testing.T) *harness {
	t.Helper()
	audit := &recRecorder{}
	idp, err := embedded.New(nil, "wardyn.local", identitytest.NewMemRevocationStore(), audit)
	if err != nil {
		t.Fatalf("embedded.New: %v", err)
	}
	approvals := newFakeApprovals()
	brk := &fakeBroker{}
	baseCtx, cancel := context.WithCancel(context.Background())
	var srv *Server
	// Cancel, then join the detached launch/teardown work (goBackground), so it
	// cannot log into a slog default a later test installs (#1315).
	t.Cleanup(func() {
		cancel()
		srv.WaitBackground()
	})
	srv = New(Config{
		BaseCtx:     baseCtx,
		Identity:    idp,
		Approvals:   approvals,
		Broker:      brk,
		Audit:       audit,
		AdminToken:  adminToken,
		TrustDomain: "wardyn.local",
		DefaultPolicy: types.RunPolicySpec{
			AllowedDomains:      []string{"api.anthropic.com"},
			MinConfinementClass: types.CC2,
		},
		ControlPlaneURL: "http://wardynd:8080",
	})
	return &harness{srv: srv, idp: idp, approvals: approvals, broker: brk, audit: audit, baseCtx: baseCtx}
}

// baseTestConfig returns the Config preamble shared by most handler tests
// that build their own Server rather than using newHarness directly: embedded
// identity/audit from h, admin auth, and the fixed trust domain/control-plane
// URL every one of those call sites repeated verbatim. Callers can still
// override any field (Store, DefaultPolicy, ScanAIAdvisor, ...) on the
// returned value before calling New.
func baseTestConfig(h *harness, st store.Store) Config {
	return Config{
		Identity:        h.idp,
		Audit:           h.audit,
		AdminToken:      adminToken,
		TrustDomain:     "wardyn.local",
		ControlPlaneURL: "http://wardynd:8080",
		Store:           st,
		BaseCtx:         h.baseCtx,
	}
}

func (h *harness) mintRunToken(t *testing.T, runID uuid.UUID) string {
	t.Helper()
	id, err := h.idp.MintRunIdentity(context.Background(), runID, "alice@example.com", "", internalAudience, false)
	if err != nil {
		t.Fatalf("mint run identity: %v", err)
	}
	return id.Token
}

// panicCatcher is a minimal middleware.LogEntry (go-chi/chi/v5/middleware):
// Write is a no-op (nothing in this package reads a request log), and Panic
// records what routes.go's middleware.Recoverer recovered. Recoverer calls
// GetLogEntry(r).Panic(rvr, stack) whenever the request context carries a
// LogEntry INSTEAD OF just printing the stack — a seam chi ships for exactly
// this, that production code never uses (wardynd sets no LogFormatter, so
// GetLogEntry(r) is always nil there; grep WithLogEntry|RequestLogger outside
// _test.go is empty). Guarded by a mutex: httptest.NewServer(panicFails(...))
// serves each request on its OWN connection goroutine (net/http.Server.Serve),
// never the test's own, so the write here and panicFails' read below can race.
type panicCatcher struct {
	mu        sync.Mutex
	recovered bool
	v         any
	stack     []byte
}

func (c *panicCatcher) Write(int, int, http.Header, time.Duration, interface{}) {}

func (c *panicCatcher) Panic(v any, stack []byte) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.recovered, c.v, c.stack = true, v, stack
}

func (c *panicCatcher) take() (v any, stack []byte, ok bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.v, c.stack, c.recovered
}

// panicFails wraps h so any panic its router recovers, across every request
// the wrapped handler serves, fails t instead of answering with an
// unremarkable 500 that every assertion still matches (#338). The check runs
// in t.Cleanup rather than inline: a DIRECT h.ServeHTTP(w, r) call (do/doSSO,
// every raw ServeHTTP site in the package) executes on the test's own
// goroutine and could fail immediately, but httptest.NewServer(panicFails(t,
// h)) serves each connection on a goroutine net/http.Server spawns — where
// calling t.FailNow is unsafe (testing.T's own doc comment) — so both forms
// go through the one path that IS always safe. Every srv.Handler().ServeHTTP
// / httptest.NewServer(srv.Handler()) call site in the package wraps its
// handler with this rather than calling it bare, so no test path bypasses
// the check. Nothing about the response or the production logging path
// changes — this only reads what Recoverer already computes.
func panicFails(t testing.TB, h http.Handler) http.Handler {
	t.Helper()
	c := &panicCatcher{}
	t.Cleanup(func() {
		if v, stack, ok := c.take(); ok {
			t.Fatalf("recovered a panic instead of answering it — a recovered panic must fail its test (#338):\n%v\n%s", v, stack)
		}
	})
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h.ServeHTTP(w, middleware.WithLogEntry(r, c))
	})
}

// panicIsTheFixture is panicFails' one exemption: a handler whose panic IS the
// thing under test — metrics_test.go's scrapePanicStore, the #323
// reintroduction fixture — where a recovered panic is the fixture firing, not
// a defect. The check is INVERTED rather than dropped: the test fails if
// nothing panicked, so an exempted call site cannot quietly stop exercising
// the fixture it was exempted for.
func panicIsTheFixture(t testing.TB, h http.Handler) http.Handler {
	t.Helper()
	c := &panicCatcher{}
	t.Cleanup(func() {
		if _, _, ok := c.take(); !ok {
			t.Fatalf("no panic was recovered, but this call site exists to drive one (#338/#323)")
		}
	})
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h.ServeHTTP(w, middleware.WithLogEntry(r, c))
	})
}

func do(t *testing.T, srv *Server, method, path, bearer, body string) *httptest.ResponseRecorder {
	t.Helper()
	return doVia(t, panicFails, srv, method, path, bearer, body)
}

// doFrom is do() from the TCP peer peer. A test that sends many bearers that are not the admin token gives
// them their own addresses, so none meets the admin-token limiter's per-address burst (admin_token_limiter.go).
func doFrom(t *testing.T, srv *Server, peer, method, path, bearer, body string) *httptest.ResponseRecorder {
	t.Helper()
	return doVia(t, func(tb testing.TB, h http.Handler) http.Handler {
		inner := panicFails(tb, h)
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			r.RemoteAddr = peer
			inner.ServeHTTP(w, r)
		})
	}, srv, method, path, bearer, body)
}

// doVia is do's body with the panic-catcher wrapper as a parameter, so the one
// test whose fixture panics on purpose reuses the same request shape.
func doVia(t *testing.T, wrap func(testing.TB, http.Handler) http.Handler, srv *Server, method, path, bearer, body string) *httptest.ResponseRecorder {
	t.Helper()
	var r *http.Request
	if body == "" {
		r = httptest.NewRequest(method, path, nil)
	} else {
		r = httptest.NewRequest(method, path, strings.NewReader(body))
	}
	if bearer != "" {
		r.Header.Set("Authorization", "Bearer "+bearer)
	}
	// FIX #8: the local-mode no-auth surface now requires a loopback Host
	// (DNS-rebinding guard). httptest.NewRequest defaults Host to "example.com",
	// which the guard rejects; real local-mode requests always arrive on a
	// loopback Host (the Compose default publishes 127.0.0.1). Model that here so
	// local-mode tests exercise the allowed path; non-local tests ignore Host.
	r.Host = "127.0.0.1"
	// N1: the local-mode bypass ALSO requires a loopback TCP peer (RemoteAddr).
	// httptest.NewRequest defaults RemoteAddr to "192.0.2.1:1234" (TEST-NET, non-
	// loopback), which the guard rejects; a real local-mode request arrives from a
	// loopback peer. Model that so local-mode tests exercise the allowed path.
	r.RemoteAddr = "127.0.0.1:54321"
	w := httptest.NewRecorder()
	wrap(t, srv.Handler()).ServeHTTP(deadlineRecorder{w}, r)
	return w
}

// lastAuditEvent returns the LAST recorded event with the given action (a
// pipeline can record several of the same action across rounds/subtests; the
// last one is the one the current round just wrote). Fails the test if none.
func lastAuditEvent(t *testing.T, events []types.AuditEvent, action string) types.AuditEvent {
	t.Helper()
	for i := len(events) - 1; i >= 0; i-- {
		if events[i].Action == action {
			return events[i]
		}
	}
	t.Fatalf("no %q audit event recorded (have %d events)", action, len(events))
	return types.AuditEvent{}
}

// tests

func TestHealthz(t *testing.T) {
	h := newHarness(t)
	w := do(t, h.srv, http.MethodGet, "/healthz", "", "")
	if w.Code != http.StatusOK {
		t.Fatalf("healthz code = %d", w.Code)
	}
	var body map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if body["identity_provider"] != "embedded" {
		t.Errorf("identity_provider = %v, want embedded", body["identity_provider"])
	}
	// The daemon's build must be answerable without a credential (support issues,
	// CLI/server skew after a rolling upgrade).
	if body["version"] != version.Version {
		t.Errorf("version = %v, want %s", body["version"], version.Version)
	}
	// confinement_names lets a scriptable consumer learn the CC-code -> friendly
	// tier name mapping (IFC2) instead of hardcoding the UI's cc-meta.ts labels.
	names, _ := body["confinement_names"].(map[string]any)
	if names["CC1"] != "Fence" || names["CC2"] != "Wall" || names["CC3"] != "Vault" {
		t.Errorf("confinement_names = %v, want CC1/CC2/CC3 -> Fence/Wall/Vault", names)
	}
}

// enforcementWordRunner is a driver that DOES declare the ephemeral-disk
// enforcement word, so the exclusion below is a real assertion rather than a
// tautology over a fake that never had one to leak.
type enforcementWordRunner struct{ runner.Runner }

func (enforcementWordRunner) Name() string { return "k8s" }
func (enforcementWordRunner) Capabilities(context.Context) (runner.Capabilities, error) {
	return runner.Capabilities{
		Driver:                   "k8s",
		ConfinementClasses:       []types.ConfinementClass{types.CC1},
		EphemeralDiskEnforcement: types.StorageEnforcementEviction,
	}, nil
}

// TestHealthz_OmitsTheEnforcementWord pins the half healthz.go states only in a
// comment: the word is OPERATOR DETAIL, redactSetupStatusForUser strips it
// from /setup/status for a member (setup_test.go), and /healthz is ANONYMOUS —
// so it must not carry it at all. handleHealthz composes its body field by
// field precisely so a field added to the setup status never appears here by
// accident; this is the test that notices when one does.
func TestHealthz_OmitsTheEnforcementWord(t *testing.T) {
	srv := New(Config{BaseCtx: testBaseCtx(t), Runner: enforcementWordRunner{}})
	w := do(t, srv, http.MethodGet, "/healthz", "", "")
	if w.Code != http.StatusOK {
		t.Fatalf("healthz code = %d", w.Code)
	}
	body := w.Body.String()
	if strings.Contains(body, "ephemeral_disk_enforcement") {
		t.Errorf("/healthz carries the capability field; body = %s", body)
	}
	if strings.Contains(body, string(types.StorageEnforcementEviction)) {
		t.Errorf("/healthz carries the enforcement WORD under some other key; body = %s", body)
	}
}

// TestHealthz_NetworkPolicy proves handleHealthz's "network_policy" field is
// wired to the same k8sNetpolVerdict setupRunnerInfo uses (TestK8sNetpolVerdict,
// setup_test.go, covers the pure grading): a k8s runner's live verdict reaches
// the anonymous /healthz body, a non-k8s driver never sprouts the key at all
// (not even a JSON null — a Docker deployment's /healthz shape must not
// change), and a k8s driver whose Capabilities() call itself errors reports no
// verdict rather than the stronger "enforced" claim.
func TestHealthz_NetworkPolicy(t *testing.T) {
	decode := func(t *testing.T, srv *Server) map[string]any {
		t.Helper()
		w := do(t, srv, http.MethodGet, "/healthz", "", "")
		if w.Code != http.StatusOK {
			t.Fatalf("healthz code = %d", w.Code)
		}
		var body map[string]any
		if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
			t.Fatalf("decode: %v", err)
		}
		return body
	}

	t.Run("k8s enforced", func(t *testing.T) {
		srv := New(Config{BaseCtx: testBaseCtx(t), Runner: k8sRunner{networkPolicy: true}})
		body := decode(t, srv)
		if body["network_policy"] != "enforced" {
			t.Errorf("network_policy = %v, want enforced", body["network_policy"])
		}
	})
	t.Run("k8s unenforced", func(t *testing.T) {
		srv := New(Config{BaseCtx: testBaseCtx(t), Runner: k8sRunner{}})
		body := decode(t, srv)
		if body["network_policy"] != "unenforced" {
			t.Errorf("network_policy = %v, want unenforced", body["network_policy"])
		}
	})
	t.Run("k8s acknowledged", func(t *testing.T) {
		srv := New(Config{BaseCtx: testBaseCtx(t), Runner: k8sRunner{networkPolicyAcknowledged: true}})
		body := decode(t, srv)
		if body["network_policy"] != "acknowledged" {
			t.Errorf("network_policy = %v, want acknowledged", body["network_policy"])
		}
		if v, ok := body["network_policy_checked_at"]; ok {
			t.Errorf("network_policy_checked_at = %v, want absent when the runner reports no check time", v)
		}
	})
	// A failed re-check shows as its own grade with the time of the check that produced it.
	t.Run("k8s re-check refused", func(t *testing.T) {
		at := time.Now().UTC().Truncate(time.Second)
		check := runner.NetPolCheck{Verdict: runner.NetPolRefused, At: at}
		srv := New(Config{BaseCtx: testBaseCtx(t), Runner: k8sRecheckRunner{k8sRunner: k8sRunner{networkPolicy: true}, check: check}})
		body := decode(t, srv)
		if body["network_policy"] != "refused" || body["network_policy_checked_at"] != at.Format(time.RFC3339) {
			t.Errorf("network_policy = %v checked %v, want refused checked %s", body["network_policy"], body["network_policy_checked_at"], at.Format(time.RFC3339))
		}
	})
	// A connected Kubernetes runner's verdict counts: the worst of this daemon's and the runners' wins,
	// with its own time, and network_policy_source says when it is a runner's. An offline runner's last
	// verdict does not count; neither does one from caps that name no runs namespaces (not Kubernetes).
	t.Run("connected runner's worse verdict wins", func(t *testing.T) {
		at := time.Now().UTC().Truncate(time.Second)
		local := runner.NetPolCheck{Verdict: runner.NetPolEnforced, At: at}
		srv := New(Config{BaseCtx: testBaseCtx(t), Runner: k8sRecheckRunner{k8sRunner: k8sRunner{networkPolicy: true}, check: local}})
		remoteAt := at.Add(-time.Minute)
		link := connectK8sRunner(t, srv, runner.NetPolCheck{Verdict: runner.NetPolRefused, At: remoteAt})
		connectK8sRunner(t, srv, runner.NetPolCheck{Verdict: runner.NetPolEnforced, At: at.Add(-time.Hour)})
		connectRunner(t, srv, uuid.New(), substrate.ClassSupport{NetworkPolicyCheck: runner.NetPolCheck{Verdict: runner.NetPolUnenforced, At: at}})
		body := decode(t, srv)
		if body["network_policy"] != "refused" || body["network_policy_checked_at"] != remoteAt.Format(time.RFC3339) || body["network_policy_source"] != "runner" {
			t.Errorf("network_policy = %v checked %v source %v, want the runner's refused checked %s, source runner",
				body["network_policy"], body["network_policy_checked_at"], body["network_policy_source"], remoteAt.Format(time.RFC3339))
		}
		link.online = false
		body = decode(t, srv)
		if body["network_policy"] != "enforced" || body["network_policy_checked_at"] != at.Format(time.RFC3339) {
			t.Errorf("runner offline: network_policy = %v checked %v, want the daemon's own enforced at %s", body["network_policy"], body["network_policy_checked_at"], at.Format(time.RFC3339))
		}
		if v, ok := body["network_policy_source"]; ok {
			t.Errorf("network_policy_source = %v with the daemon's own verdict, want absent", v)
		}
	})
	// On a tie the daemon's own check stands, its verdict, time and no source, whichever check is older:
	// a runner's verdict shows only when it is strictly worse.
	t.Run("equal verdicts: the daemon's own check stands", func(t *testing.T) {
		at := time.Now().UTC().Truncate(time.Second)
		for _, tc := range []struct {
			name        string
			own, remote time.Time
		}{
			{"runner older", at, at.Add(-10 * time.Minute)},
			{"daemon older", at.Add(-10 * time.Minute), at},
		} {
			local := runner.NetPolCheck{Verdict: runner.NetPolRefused, At: tc.own}
			srv := New(Config{BaseCtx: testBaseCtx(t), Runner: k8sRecheckRunner{k8sRunner: k8sRunner{networkPolicy: true}, check: local}})
			connectK8sRunner(t, srv, runner.NetPolCheck{Verdict: runner.NetPolRefused, At: tc.remote})
			body := decode(t, srv)
			source, hasSource := body["network_policy_source"]
			if body["network_policy"] != "refused" || body["network_policy_checked_at"] != tc.own.Format(time.RFC3339) || hasSource {
				t.Errorf("%s: network_policy = %v checked %v source %v; want refused at the daemon's own check %s, no source",
					tc.name, body["network_policy"], body["network_policy_checked_at"], source, tc.own.Format(time.RFC3339))
			}
		}
	})
	t.Run("docker daemon reports a connected k8s runner's verdict", func(t *testing.T) {
		at := time.Now().UTC().Truncate(time.Second)
		srv := New(Config{BaseCtx: testBaseCtx(t), Runner: &fakeRunner{}})
		connectK8sRunner(t, srv, runner.NetPolCheck{Verdict: runner.NetPolNotProven, At: at})
		body := decode(t, srv)
		if body["network_policy"] != "not_proven" || body["network_policy_checked_at"] != at.Format(time.RFC3339) || body["network_policy_source"] != "runner" {
			t.Errorf("network_policy = %v checked %v source %v, want not_proven checked %s, source runner", body["network_policy"], body["network_policy_checked_at"], body["network_policy_source"], at.Format(time.RFC3339))
		}
	})
	// A runner's check time past the clock skew is dropped; its verdict stays.
	t.Run("a runner's future check time is dropped", func(t *testing.T) {
		srv := New(Config{BaseCtx: testBaseCtx(t), Runner: &fakeRunner{}})
		connectK8sRunner(t, srv, runner.NetPolCheck{Verdict: runner.NetPolRefused, At: time.Now().Add(2 * runnerClockSkew)})
		body := decode(t, srv)
		if v, ok := body["network_policy_checked_at"]; body["network_policy"] != "refused" || ok {
			t.Errorf("network_policy = %v checked %v, want refused with no check time", body["network_policy"], v)
		}
	})
	// A Kubernetes daemon that cannot read its own verdict stays "could not confirm" (no field): a
	// runner's better verdict must not fill in for it, and only one at least as bad as not_proven shows.
	t.Run("k8s driver unreadable: a runner's enforced does not hide it", func(t *testing.T) {
		srv := New(Config{BaseCtx: testBaseCtx(t), Runner: k8sRunner{capsErr: errors.New("k8s api unreachable")}})
		connectK8sRunner(t, srv, runner.NetPolCheck{Verdict: runner.NetPolEnforced, At: time.Now().UTC()})
		connectK8sRunner(t, srv, runner.NetPolCheck{Verdict: runner.NetPolAcknowledged, At: time.Now().UTC()})
		body := decode(t, srv)
		if v, ok := body["network_policy"]; ok {
			t.Errorf("network_policy = %v, want absent while the daemon's own verdict cannot be read", v)
		}
		connectK8sRunner(t, srv, runner.NetPolCheck{Verdict: runner.NetPolRefused, At: time.Now().UTC()})
		body = decode(t, srv)
		if body["network_policy"] != "refused" || body["network_policy_source"] != "runner" {
			t.Errorf("network_policy = %v source %v, want a runner's refused", body["network_policy"], body["network_policy_source"])
		}
	})
	// Negative control: a non-k8s driver must OMIT the key entirely, never
	// report it as "" — a Docker deployment must not sprout this field.
	t.Run("docker driver omits the field", func(t *testing.T) {
		srv := New(Config{BaseCtx: testBaseCtx(t), Runner: &fakeRunner{}})
		body := decode(t, srv)
		if v, ok := body["network_policy"]; ok {
			t.Errorf("network_policy = %v, want key entirely absent", v)
		}
	})
	// Negative control: a k8s driver whose Capabilities() call itself errors
	// must never report "enforced" (or any verdict) — it reports no field, the
	// same as a non-k8s driver, never a silent false claim of enforcement.
	t.Run("k8s driver, Capabilities() errors: omits the field", func(t *testing.T) {
		srv := New(Config{BaseCtx: testBaseCtx(t), Runner: k8sRunner{capsErr: errors.New("k8s api unreachable")}})
		body := decode(t, srv)
		if v, ok := body["network_policy"]; ok {
			t.Errorf("network_policy = %v, want key entirely absent on a Capabilities() error", v)
		}
	})
}

// connectK8sRunner connects a new Kubernetes runner (its caps name a runs namespace) whose caps carry
// check, and returns its link.
func connectK8sRunner(t *testing.T, srv *Server, check runner.NetPolCheck) *capsTransport {
	t.Helper()
	sub, link := connectRunner(t, srv, uuid.New(), substrate.ClassSupport{})
	data, err := json.Marshal(runnerwire.Caps{Support: substrate.ClassSupport{NetworkPolicyCheck: check}, RunsNamespaces: []string{"wardyn-runs"}})
	if err != nil {
		t.Fatal(err)
	}
	sub.HandleEvent(runnerwire.Event{Kind: runnerwire.EventCaps, Data: data})
	return link
}

// TestHealthz_TokenLoginAndSSOOnly pins the two bits #378/#379 added to the
// anonymous /healthz body: token_login (should the sign-in screen offer the
// admin-token form?) and sso_only (mirrors Config.SSOOnly). token_login is
// computed, never a plain field mirror, precisely so a token that CANNOT work
// as a human sign-in path — sso-only's second front door, or member mode's
// process credential (deploy/desktop/wardyn.env.m-prime.example) — is never
// advertised as one.
func TestHealthz_TokenLoginAndSSOOnly(t *testing.T) {
	decode := func(t *testing.T, srv *Server) map[string]any {
		t.Helper()
		w := do(t, srv, http.MethodGet, "/healthz", "", "")
		if w.Code != http.StatusOK {
			t.Fatalf("healthz code = %d", w.Code)
		}
		var body map[string]any
		if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
			t.Fatalf("decode: %v", err)
		}
		return body
	}

	for _, tc := range []struct {
		name           string
		cfg            Config
		wantTokenLogin bool
		wantSSOOnly    bool
	}{
		{
			name:           "plain token deployment: token works, no sso_only",
			cfg:            Config{AdminToken: "tok"},
			wantTokenLogin: true,
		},
		{
			name:           "no token, no sso, no member: nothing to offer (local-mode/misconfigured)",
			cfg:            Config{},
			wantTokenLogin: false,
		},
		{
			name:           "sso-only: token forced off even if a token were somehow set",
			cfg:            Config{AdminToken: "tok", SSOOnly: true},
			wantTokenLogin: false,
			wantSSOOnly:    true,
		},
		{
			name:           "member mode: the token is a process credential, never a human sign-in path",
			cfg:            Config{AdminToken: "tok", MemberMode: true},
			wantTokenLogin: false,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := decode(t, New(tc.cfg))
			if got := body["token_login"]; got != tc.wantTokenLogin {
				t.Errorf("token_login = %v, want %v", got, tc.wantTokenLogin)
			}
			if got := body["sso_only"]; got != tc.wantSSOOnly {
				t.Errorf("sso_only = %v, want %v", got, tc.wantSSOOnly)
			}
		})
	}
}

// TestHealthz_SSOProvider pins sso_provider: "microsoft" only for an OIDC
// authenticator whose issuer is Entra ID, "" for no OIDC and for any other IdP.
func TestHealthz_SSOProvider(t *testing.T) {
	const tenant = "0b1c2d3e-4f50-6172-8394-a5b6c7d8e9f0"
	prefix := "/" + tenant + "/v2.0"
	issuer := "https://login.microsoftonline.com" + prefix
	idp := &gooidctest.Server{}
	idp.SetIssuer(issuer)
	mux := http.NewServeMux()
	mux.Handle(prefix+"/", http.StripPrefix(prefix, idp))
	fake := httptest.NewTLSServer(mux)
	t.Cleanup(fake.Close)
	entra, err := oidc.New(context.WithValue(context.Background(), oauth2.HTTPClient, fake.Client()), oidc.Config{
		IssuerURL: issuer, InternalIssuerURL: fake.URL + prefix,
		ClientID: "wardyn-client", ClientSecret: "secret", RedirectURL: "http://localhost/auth/callback",
		DefaultRole: oidc.RoleUser,
	}, accessTestHMACKey)
	if err != nil {
		t.Fatalf("oidc.New against the Entra-issuer fake: %v", err)
	}
	for _, tc := range []struct {
		name string
		oidc *oidc.Authenticator
		want string
	}{
		{"entra issuer", entra, "microsoft"},
		{"other issuer", &oidc.Authenticator{}, ""},
		{"no oidc", nil, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := do(t, New(Config{OIDC: tc.oidc}), http.MethodGet, "/healthz", "", "")
			var body map[string]any
			if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
				t.Fatalf("decode: %v", err)
			}
			if got, ok := body["sso_provider"]; !ok || got != tc.want {
				t.Errorf("sso_provider = %v (present %v), want %q", got, ok, tc.want)
			}
		})
	}
}

func TestAdminAuthRequired(t *testing.T) {
	h := newHarness(t)
	// No token.
	if w := do(t, h.srv, http.MethodGet, "/api/v1/runs", "", ""); w.Code != http.StatusUnauthorized {
		t.Errorf("no token: code = %d, want 401", w.Code)
	}
	// Wrong token.
	if w := do(t, h.srv, http.MethodGet, "/api/v1/runs", "wrong", ""); w.Code != http.StatusUnauthorized {
		t.Errorf("wrong token: code = %d, want 401", w.Code)
	}
}

func TestAdminAuthDisabledWhenNoToken(t *testing.T) {
	srv := New(Config{
		Identity:      mustIDP(t),
		Approvals:     newFakeApprovals(),
		Broker:        &fakeBroker{},
		Audit:         &recRecorder{},
		AdminToken:    "", // disabled
		DefaultPolicy: types.RunPolicySpec{MinConfinementClass: types.CC2},
	})
	// Public route must fail closed (401) when no admin token is configured.
	if w := do(t, srv, http.MethodGet, "/api/v1/runs", "anything", ""); w.Code != http.StatusUnauthorized {
		t.Errorf("disabled admin: code = %d, want 401", w.Code)
	}
	// Without single sign-on there is nothing to sign in to: the admin-token answer stays.
	if w := do(t, srv, http.MethodGet, "/api/v1/runs", "", ""); decodeErrorBody(t, w).Reason != reasonAdminTokenNotConfigured {
		t.Errorf("no token, no SSO: body = %s, want reason %s", w.Body, reasonAdminTokenNotConfigured)
	}
	// healthz still works.
	if w := do(t, srv, http.MethodGet, "/healthz", "", ""); w.Code != http.StatusOK {
		t.Errorf("healthz code = %d, want 200", w.Code)
	}
}

// A bearer with a minted token's prefix that no live token matches is told its token is revoked or unknown,
// with or without an admin token, and its auth.fail row says so; any other bearer keeps the admin token's answer,
// and the admin token itself still authenticates whatever its prefix.
func TestAdminAuthMintedBearerIsRevokedOrUnknown(t *testing.T) {
	const adminToken = "wdn_the-admin-token"
	for _, admin := range []string{"", adminToken} {
		other := reasonAdminTokenNotConfigured
		if admin != "" {
			other = reasonInvalidAdminToken
		}
		for i, c := range []struct{ bearer, want string }{
			{apiTokenPrefix + "unknown", reasonTokenRevokedOrUnknown},
			{controllerTokenPrefix + "unknown", reasonTokenRevokedOrUnknown},
			{delegatedTokenPrefix + "unknown", reasonTokenRevokedOrUnknown},
			{"anything", other},
		} {
			rec := &recRecorder{}
			srv := New(Config{Identity: mustIDP(t), Approvals: newFakeApprovals(), Broker: &fakeBroker{}, Audit: rec,
				AdminToken: admin, DefaultPolicy: types.RunPolicySpec{MinConfinementClass: types.CC2}})
			w := adminGet(t, srv, "198.51.100."+string(rune('1'+i))+":4000", c.bearer) // one peer each: no guess budget shared
			if w.Code != http.StatusUnauthorized || decodeErrorBody(t, w).Reason != c.want {
				t.Errorf("admin %q, bearer %q: %d %s, want 401 %s", admin, c.bearer, w.Code, w.Body, c.want)
			}
			var reasons []any
			for _, ev := range rec.snapshot() {
				var data map[string]any
				if ev.Action == "auth.fail" && json.Unmarshal(ev.Data, &data) == nil {
					reasons = append(reasons, data["reason"])
				}
			}
			if len(reasons) != 1 || reasons[0] != c.want {
				t.Errorf("admin %q, bearer %q: auth.fail reasons %v, want [%s]", admin, c.bearer, reasons, c.want)
			}
		}
	}
	srv := New(Config{Identity: mustIDP(t), Approvals: newFakeApprovals(), Broker: &fakeBroker{}, Audit: &recRecorder{},
		AdminToken: adminToken, DefaultPolicy: types.RunPolicySpec{MinConfinementClass: types.CC2}})
	if w := adminGet(t, srv, "198.51.100.9:4000", adminToken); w.Code == http.StatusUnauthorized {
		t.Errorf("the admin token with a minted prefix: %d %s, want it past authentication", w.Code, w.Body)
	}
}

func TestInternalAuthRejectsBadToken(t *testing.T) {
	h := newHarness(t)
	body := `{"request":{"host":"x"},"decision":"allow"}`
	// No token.
	if w := do(t, h.srv, http.MethodPost, "/api/v1/internal/decisions", "", body); w.Code != http.StatusUnauthorized {
		t.Errorf("no token: code = %d, want 401", w.Code)
	}
	// Garbage token.
	if w := do(t, h.srv, http.MethodPost, "/api/v1/internal/decisions", "not-a-jwt", body); w.Code != http.StatusUnauthorized {
		t.Errorf("garbage token: code = %d, want 401", w.Code)
	}
	// Admin token must NOT pass internal auth (wrong audience / not a JWT).
	if w := do(t, h.srv, http.MethodPost, "/api/v1/internal/decisions", adminToken, body); w.Code != http.StatusUnauthorized {
		t.Errorf("admin token on internal: code = %d, want 401", w.Code)
	}
}

// TestInternalDecisionAllowIsSuccess pins decisionOutcome's other arm: an allow
// lands as egress.allow with outcome "success" (the deny arm is pinned above;
// without this the collapse of the Allow and default arms was untested).
func TestInternalDecisionAllowIsSuccess(t *testing.T) {
	h := newHarness(t)
	runID := uuid.New()
	tok := h.mintRunToken(t, runID)
	body := `{"request":{"host":"api.example.com","method":"CONNECT"},"decision":"allow","rule_source":"policy"}`
	w := do(t, h.srv, http.MethodPost, "/api/v1/internal/decisions", tok, body)
	if w.Code != http.StatusAccepted {
		t.Fatalf("decision code = %d, want 202", w.Code)
	}
	var found bool
	for _, ev := range h.audit.events {
		if ev.Action == "egress.allow" {
			found = true
			if ev.Outcome != "success" {
				t.Errorf("egress.allow outcome = %s, want success", ev.Outcome)
			}
			if ev.RunID == nil || *ev.RunID != runID {
				t.Errorf("egress audit run id mismatch")
			}
		}
	}
	if !found {
		t.Fatal("no egress.allow audit event recorded")
	}
}

func TestInternalDecisionPersistsAudit(t *testing.T) {
	h := newHarness(t)
	runID := uuid.New()
	tok := h.mintRunToken(t, runID)
	body := `{"request":{"host":"evil.example.com","method":"CONNECT"},"decision":"deny","rule_source":"policy"}`
	w := do(t, h.srv, http.MethodPost, "/api/v1/internal/decisions", tok, body)
	if w.Code != http.StatusAccepted {
		t.Fatalf("decision code = %d, want 202", w.Code)
	}
	// Find the egress.deny audit event attributed to the agent and bound to runID.
	var found bool
	for _, ev := range h.audit.events {
		if ev.Action == "egress.deny" {
			found = true
			if ev.ActorType != types.ActorAgent {
				t.Errorf("egress audit actor_type = %s, want agent", ev.ActorType)
			}
			if ev.Outcome != "denied" {
				t.Errorf("egress.deny outcome = %s, want denied", ev.Outcome)
			}
			if ev.RunID == nil || *ev.RunID != runID {
				t.Errorf("egress audit run id mismatch")
			}
		}
	}
	if !found {
		t.Fatalf("no egress.deny audit event recorded")
	}
}

func TestInternalApprovalRequestBindsRunFromToken(t *testing.T) {
	h := newHarness(t)
	runID := uuid.New()
	tok := h.mintRunToken(t, runID)
	body := `{"kind":"egress_domain","requested_scope":{"host":"pkg.example.com"}}`
	w := do(t, h.srv, http.MethodPost, "/api/v1/internal/approvals", tok, body)
	if w.Code != http.StatusCreated {
		t.Fatalf("internal approval code = %d, want 201; body=%s", w.Code, w.Body.String())
	}
	if len(h.approvals.requested) != 1 {
		t.Fatalf("approvals requested = %d, want 1", len(h.approvals.requested))
	}
	if got := h.approvals.requested[0].RunID; got != runID {
		t.Errorf("approval run id = %s, want %s (must bind from token, not body)", got, runID)
	}
}

// TestInternalApprovalRequestAcceptsToolCall pins the control-plane half of the
// tool-approval gate. The brokered POST /wardyn/v1/approvals (the sandbox's
// tokenless alias, local_routes.go) forwards EXACTLY this body, and the
// approvals screen reads exactly this scope — so a kind quietly dropped from
// the switch above would park every `tool_approvals: hold` run forever.
func TestInternalApprovalRequestAcceptsToolCall(t *testing.T) {
	h := newHarness(t)
	runID := uuid.New()
	tok := h.mintRunToken(t, runID)
	scope := `{"tool":"Bash","cmd":"rm -rf build","env":"AWS_PROFILE"}`
	w := do(t, h.srv, http.MethodPost, "/api/v1/internal/approvals", tok,
		`{"kind":"tool_call","requested_scope":`+scope+`}`)
	if w.Code != http.StatusCreated {
		t.Fatalf("tool_call approval code = %d, want 201; body=%s", w.Code, w.Body.String())
	}
	if len(h.approvals.requested) != 1 {
		t.Fatalf("approvals requested = %d, want 1", len(h.approvals.requested))
	}
	got := h.approvals.requested[0]
	if got.Kind != types.ApprovalToolCall || got.RunID != runID {
		t.Fatalf("stored approval = %s for run %s, want tool_call for %s", got.Kind, got.RunID, runID)
	}
	// Stored verbatim: the UI renders {tool, cmd, env} straight off this field.
	if string(got.RequestedScope) != scope {
		t.Fatalf("requested_scope = %s, want %s", got.RequestedScope, scope)
	}
}

func TestInternalApprovalRequestRejectsCredentialKind(t *testing.T) {
	h := newHarness(t)
	tok := h.mintRunToken(t, uuid.New())
	// A sidecar must not be able to raise a credential approval.
	body := `{"kind":"credential","requested_scope":{"x":1}}`
	w := do(t, h.srv, http.MethodPost, "/api/v1/internal/approvals", tok, body)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("credential kind from sidecar: code = %d, want 400", w.Code)
	}
}

func TestInternalGetApprovalCrossRunDenied(t *testing.T) {
	h := newHarness(t)
	ownerRun := uuid.New()
	otherRun := uuid.New()
	// Seed an approval owned by ownerRun.
	ap, _ := h.approvals.Request(context.Background(), types.ApprovalRequest{
		RunID: ownerRun, Kind: types.ApprovalEgressDomain, RequestedScope: json.RawMessage(`{"host":"x"}`),
	})
	// A token for otherRun must not be able to read ownerRun's approval.
	tok := h.mintRunToken(t, otherRun)
	w := do(t, h.srv, http.MethodGet, "/api/v1/internal/approvals/"+ap.ID.String(), tok, "")
	if w.Code != http.StatusNotFound {
		t.Fatalf("cross-run approval read: code = %d, want 404", w.Code)
	}
}

func TestInternalMintForGrant(t *testing.T) {
	h := newHarness(t)
	runID := uuid.New()
	tok := h.mintRunToken(t, runID)
	h.broker.minted = broker.Minted{
		Kind: types.GrantGitHubToken, JTI: "jti-1", Token: "ghs_xxx",
	}
	body := `{"grant_id":"` + uuid.New().String() + `"}`
	w := do(t, h.srv, http.MethodPost, "/api/v1/internal/credentials/mint", tok, body)
	if w.Code != http.StatusOK {
		t.Fatalf("mint code = %d, want 200; body=%s", w.Code, w.Body.String())
	}
	var resp mintResponse
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode mint resp: %v", err)
	}
	if resp.Token != "ghs_xxx" || resp.JTI != "jti-1" {
		t.Errorf("mint resp = %+v", resp)
	}
	// The broker must have been called with the run claims from the token.
	if h.broker.lastCall == nil || h.broker.lastCall.RunID != runID {
		t.Errorf("broker caller claims not bound from token")
	}
}

// An ssh_key mint names its grant's SSH host, which the proxy's ssh agent
// signs in to only; another kind's answer names none.
func TestInternalMintSSHKeyNamesItsHost(t *testing.T) {
	h := newHarness(t)
	tok := h.mintRunToken(t, uuid.New())
	for _, tc := range []struct {
		kind types.GrantKind
		want string
	}{{types.GrantSSHKey, "github.com"}, {types.GrantGitPAT, ""}} {
		h.broker.minted = broker.Minted{Kind: tc.kind, JTI: "jti-1", Token: "value", Metadata: map[string]string{"host": "github.com"}}
		w := do(t, h.srv, http.MethodPost, "/api/v1/internal/credentials/mint", tok, `{"grant_id":"`+uuid.New().String()+`"}`)
		var resp mintResponse
		if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil || w.Code != http.StatusOK || resp.Host != tc.want {
			t.Errorf("%s mint: %d %+v (%v), want host %q", tc.kind, w.Code, resp, err, tc.want)
		}
	}
}

func TestInternalMintApprovalPending(t *testing.T) {
	h := newHarness(t)
	tok := h.mintRunToken(t, uuid.New())
	apID := uuid.New()
	h.broker.mintErr = broker.ErrApprovalPending{ApprovalID: apID}
	body := `{"grant_id":"` + uuid.New().String() + `"}`
	w := do(t, h.srv, http.MethodPost, "/api/v1/internal/credentials/mint", tok, body)
	if w.Code != http.StatusConflict {
		t.Fatalf("pending mint code = %d, want 409", w.Code)
	}
	var resp map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &resp)
	if resp["approval_id"] != apID.String() {
		t.Errorf("approval_id = %v, want %s", resp["approval_id"], apID)
	}
	// The LITERAL, not mintConflictPending: comparing the decoded JSON against
	// the very constant the handler wrote is self-referential — all four wire
	// values could be renamed with the suite green. A wire contract is
	// pinned by its bytes.
	if resp["code"] != "pending" {
		t.Errorf("code = %v, want %q (W19-W19a-2)", resp["code"], "pending")
	}
}

func TestInternalMintScopeMismatchFailsClosed(t *testing.T) {
	h := newHarness(t)
	tok := h.mintRunToken(t, uuid.New())
	h.broker.mintErr = broker.ErrScopeMismatch
	body := `{"grant_id":"` + uuid.New().String() + `"}`
	w := do(t, h.srv, http.MethodPost, "/api/v1/internal/credentials/mint", tok, body)
	if w.Code != http.StatusConflict {
		t.Fatalf("scope mismatch code = %d, want 409", w.Code)
	}
	var resp map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &resp)
	if resp["code"] != "scope_mismatch" { // literal, not the constant: a renamed constant must not hide a wire change
		t.Errorf("code = %v, want %q (W19-W19a-2)", resp["code"], "scope_mismatch")
	}
}

// TestInternalMintAlreadyMintedCarriesDiscriminatingCode: three distinct
// fail-closed conditions share the 409 status, so a "code" field
// distinguishes them. Without it the "already minted" (single-use) case
// decodes in cmd/wardyn-git-helper's callMint as an approval-pending 409
// with no approval_id, surfacing "mint returned 409 without approval_id" for
// the second git operation of an approval-gated run instead of naming
// single-use as the real cause.
func TestInternalMintAlreadyMintedCarriesDiscriminatingCode(t *testing.T) {
	h := newHarness(t)
	tok := h.mintRunToken(t, uuid.New())
	h.broker.mintErr = broker.ErrAlreadyMinted
	body := `{"grant_id":"` + uuid.New().String() + `"}`
	w := do(t, h.srv, http.MethodPost, "/api/v1/internal/credentials/mint", tok, body)
	if w.Code != http.StatusConflict {
		t.Fatalf("already-minted code = %d, want 409", w.Code)
	}
	var resp map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &resp)
	if resp["code"] != "already_minted" { // literal, not the constant: a renamed constant must not hide a wire change
		t.Errorf("code = %v, want %q — the git helper cannot otherwise tell this apart from a pending/denied 409", resp["code"], "already_minted")
	}
	if _, hasApprovalID := resp["approval_id"]; hasApprovalID {
		t.Errorf("already-minted response carries approval_id = %v, want none (this is not an approval-flow condition)", resp["approval_id"])
	}
}

func TestInternalMintRequiresSPIRE(t *testing.T) {
	h := newHarness(t)
	tok := h.mintRunToken(t, uuid.New())
	h.broker.mintErr = broker.ErrRequiresSPIRE
	body := `{"grant_id":"` + uuid.New().String() + `"}`
	w := do(t, h.srv, http.MethodPost, "/api/v1/internal/credentials/mint", tok, body)
	if w.Code != http.StatusUnprocessableEntity {
		t.Fatalf("cloud_sts mint code = %d, want 422", w.Code)
	}
}

func mustIDP(t *testing.T) *embedded.Provider {
	t.Helper()
	idp, err := embedded.New(nil, "wardyn.local", identitytest.NewMemRevocationStore(), &recRecorder{})
	if err != nil {
		t.Fatalf("embedded.New: %v", err)
	}
	return idp
}

// TestDecideTwice_SecondIs409AndKeepsFirstDecision pins fakeApprovals.Decide to the real contract:
// the second decision on a row answers 409 and leaves the first one in place.
func TestDecideTwice_SecondIs409AndKeepsFirstDecision(t *testing.T) {
	h := newHarness(t)
	runID := uuid.New()
	st := &dispatchTestStore{
		run:   types.AgentRun{ID: runID, CreatedBy: "t@example.com"},
		state: types.RunRunning,
	}
	fa := newFakeApprovals()
	apID := seedPendingApproval(t, fa, runID)
	cfg := baseTestConfig(h, st)
	cfg.Approvals = fa
	cfg.Audit = &syncAudit{}
	srv := New(cfg)

	if w := do(t, srv, http.MethodPost, "/api/v1/approvals/"+apID.String()+"/approve", adminToken, ""); w.Code != http.StatusOK {
		t.Fatalf("first approve: code = %d, want 200. body=%s", w.Code, w.Body.String())
	}
	w := do(t, srv, http.MethodPost, "/api/v1/approvals/"+apID.String()+"/deny", adminToken, "")
	if w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), reasonApprovalAlreadyDecided) {
		t.Fatalf("second decision: code = %d body=%s, want 409 %s", w.Code, w.Body.String(), reasonApprovalAlreadyDecided)
	}
	if ap, _ := fa.Get(context.Background(), apID); ap.State != types.ApprovalApproved {
		t.Errorf("state after a refused second decision = %q, want the first decision (APPROVED) kept", ap.State)
	}
	if _, err := fa.Decide(context.Background(), uuid.New(), types.ActorHuman, types.ApprovalDecision{State: types.ApprovalApproved}); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("Decide of an unknown id = %v, want store.ErrNotFound", err)
	}
}
