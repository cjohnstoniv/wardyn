// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/auth/oidc"
	"github.com/cjohnstoniv/wardyn/internal/authz"
	"github.com/cjohnstoniv/wardyn/internal/placement"
	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// uiTokenStore adds the API-token table to the gateway's fake store: the bearer arm resolves through it.
type uiTokenStore struct {
	*uiMemStore
	mu     sync.Mutex
	tokens map[string]types.APIToken
	// lookupErr, when set, fails every lookup (failed counts them): the store cannot answer.
	lookupErr error
	failed    int
	// hang, when set, holds every lookup until it is closed (hung counts them): the store does not answer.
	hang chan struct{}
	hung int
	// runErr and policyErr, when set, fail every read of the run and of its policy's audit events.
	runErr, policyErr error
	// runReads counts the reads of a run.
	runReads int
}

func (s *uiTokenStore) GetRun(ctx context.Context, id uuid.UUID) (types.AgentRun, error) {
	s.mu.Lock()
	err := s.runErr
	s.runReads++
	s.mu.Unlock()
	if err != nil {
		return types.AgentRun{}, err
	}
	return s.uiMemStore.GetRun(ctx, id)
}

func (s *uiTokenStore) QueryAuditEvents(ctx context.Context, runID uuid.UUID, limit int) ([]types.AuditEvent, error) {
	s.mu.Lock()
	err := s.policyErr
	s.mu.Unlock()
	if err != nil {
		return nil, err
	}
	return s.uiMemStore.QueryAuditEvents(ctx, runID, limit)
}

// runReadCount is how many times a run has been read.
func (s *uiTokenStore) runReadCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.runReads
}

// failReads makes every read of the run and of its policy fail with err (nil answers again).
func (s *uiTokenStore) failReads(err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.runErr, s.policyErr = err, err
}

// GetAPITokenByRaw answers as the store's lookup does: a revoked or expired token is no token.
func (s *uiTokenStore) GetAPITokenByRaw(_ context.Context, raw string) (types.APIToken, error) {
	s.mu.Lock()
	if hang := s.hang; hang != nil {
		s.hung++
		s.mu.Unlock()
		<-hang
		s.mu.Lock()
	}
	defer s.mu.Unlock()
	if s.lookupErr != nil {
		s.failed++
		return types.APIToken{}, s.lookupErr
	}
	t, ok := s.tokens[raw]
	if !ok || t.RevokedAt != nil || (t.ExpiresAt != nil && !time.Now().Before(*t.ExpiresAt)) {
		return types.APIToken{}, store.ErrNotFound
	}
	return t, nil
}

// failLookups makes every lookup fail with err (nil answers again) and returns how many have failed so far.
func (s *uiTokenStore) failLookups(err error) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.lookupErr = err
	return s.failed
}

// failedLookups is how many lookups have failed.
func (s *uiTokenStore) failedLookups() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.failed
}

// hangLookups holds every lookup from now until the test ends.
func (s *uiTokenStore) hangLookups(t *testing.T) {
	hang := make(chan struct{})
	t.Cleanup(func() { close(hang) })
	s.mu.Lock()
	defer s.mu.Unlock()
	s.hang = hang
}

// hungLookups is how many lookups have been held.
func (s *uiTokenStore) hungLookups() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.hung
}

// update changes the stored token raw, as a revoke or an expiry would.
func (s *uiTokenStore) update(raw string, change func(*types.APIToken)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	t := s.tokens[raw]
	change(&t)
	s.tokens[raw] = t
}

func (s *uiTokenStore) TouchAPIToken(context.Context, uuid.UUID, time.Time) error { return nil }

// inboundHarness is newUIHarness whose app "code" is declared inbound with callers, whose backend echoes
// the headers it was sent, and whose store holds an inbound token for the owner ("wdn_alice"), one for
// bob ("wdn_bob"), one for carol ("wdn_carol") and an API token for the owner ("wdn_api").
func inboundHarness(t *testing.T, callers ...string) (*uiHarness, chan http.Header) {
	t.Helper()
	seen := make(chan http.Header, 64)
	return inboundHarnessOn(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen <- r.Header.Clone()
		_, _ = io.WriteString(w, "sandbox app")
	}), callers...), seen
}

// inboundHarnessOn is inboundHarness with backend as the app.
func inboundHarnessOn(t *testing.T, backend http.Handler, callers ...string) *uiHarness {
	t.Helper()
	h := newUIHarness(t, backend)
	h.store.putEffectivePolicy(h.run.ID, types.RunPolicySpec{MinConfinementClass: types.CC2,
		UIApps: []types.UIApp{{Name: "code", Port: uiTestPort, Inbound: true, Callers: callers}}})
	token := func(principal, kind string) types.APIToken {
		return types.APIToken{ID: uuid.New(), Principal: principal, Email: principal + "@example.com", Kind: kind,
			CreatedAt: time.Now().Add(-time.Hour)}
	}
	h.srv.cfg.Store = &uiTokenStore{uiMemStore: h.store, tokens: map[string]types.APIToken{
		"wdn_alice": token(h.owner, types.APITokenKindInbound),
		"wdn_bob":   token("bob", types.APITokenKindInbound),
		"wdn_carol": token("carol", types.APITokenKindInbound),
		"wdn_api":   token(h.owner, types.APITokenKindAPI),
	}}
	return h
}

// call is one bearer request to the app, with mutate applied.
func (h *uiHarness) call(token string, mutate func(*http.Request)) *httptest.ResponseRecorder {
	h.t.Helper()
	return h.relay("/api/health?x=1", nil, func(r *http.Request) {
		r.Header.Set("Authorization", "Bearer "+token)
		if mutate != nil {
			mutate(r)
		}
	})
}

func respondedReason(t *testing.T, rec *httptest.ResponseRecorder) string {
	t.Helper()
	var body errorBody
	_ = json.Unmarshal(rec.Body.Bytes(), &body)
	return body.Reason
}

// TestUIGateway_InboundToken: an inbound token calls an inbound app as its owner or a named caller; every
// other bearer is the one 401, and a live token with no reach here the one 404.
func TestUIGateway_InboundToken(t *testing.T) {
	t.Run("the owner's token calls, audited without the query", func(t *testing.T) {
		h, _ := inboundHarness(t)
		if rec := h.call("wdn_alice", nil); rec.Code != http.StatusOK || rec.Body.String() != "sandbox app" {
			t.Fatalf("call = %d %s, want 200", rec.Code, rec.Body.String())
		}
		rows := h.audit.auditRows("inbound.allow", "success")
		if len(rows) != 1 || rows[0].Actor != h.owner || rows[0].Target != "code" {
			t.Fatalf("inbound.allow rows = %+v, want one by %s on code", rows, h.owner)
		}
		var data map[string]any
		_ = json.Unmarshal(rows[0].Data, &data)
		if data["via"] != "token" || data["caller"] != "owner" || data["path"] != "/api/health" || data["method"] != http.MethodGet || data["token_id"] == nil {
			t.Errorf("inbound.allow data = %v, want via token, caller owner, path /api/health, a token_id", data)
		}
	})

	t.Run("a named caller calls; the sandbox learns who, never the token", func(t *testing.T) {
		h, seen := inboundHarness(t, "user:bob")
		rec := h.call("wdn_bob", func(r *http.Request) {
			r.Header.Set("X-Wardyn-Caller", "alice")
			r.Header.Set("X-Wardyn-Run", "spoof")
		})
		if rec.Code != http.StatusOK {
			t.Fatalf("call = %d %s, want 200", rec.Code, rec.Body.String())
		}
		got := <-seen
		if got.Get("Authorization") != "" || got.Get("X-Wardyn-Run") != "" {
			t.Errorf("the token or a client X-Wardyn-* header reached the sandbox: %v", got)
		}
		if got.Get("X-Wardyn-Caller") != "bob" || got.Get("X-Wardyn-Caller-Email") != "bob@example.com" {
			t.Errorf("caller headers = %q / %q, want bob", got.Get("X-Wardyn-Caller"), got.Get("X-Wardyn-Caller-Email"))
		}
		if !h.audit.hasDataValue("caller", "user:bob") {
			t.Errorf("no inbound.allow names the caller entry; rows: %v", h.audit.actions())
		}
	})

	for _, tc := range []struct{ name, token string }{
		{"an unknown token", "wdn_nobody"},
		{"an API token", "wdn_api"},
	} {
		t.Run(tc.name+" is 401", func(t *testing.T) {
			h, _ := inboundHarness(t)
			rec := h.call(tc.token, nil)
			if rec.Code != http.StatusUnauthorized || respondedReason(t, rec) != reasonInboundCredentialInvalid || rec.Header().Get("WWW-Authenticate") != "Bearer" {
				t.Fatalf("call = %d %s %v, want 401 %s with WWW-Authenticate", rec.Code, rec.Body.String(), rec.Header(), reasonInboundCredentialInvalid)
			}
			if !h.audit.hasDataValue("reason", inboundDenyCredentialInvalid) {
				t.Errorf("no inbound.deny credential_invalid; reasons: %s", h.audit.dataReasons())
			}
		})
	}

	t.Run("no reach is one 404", func(t *testing.T) {
		answer := func(h *uiHarness, path string) (int, string) {
			rec := h.relay("", nil, func(r *http.Request) {
				r.URL.Path = path
				r.Header.Set("Authorization", "Bearer wdn_carol")
			})
			return rec.Code, rec.Body.String()
		}
		h, _ := inboundHarness(t, "user:bob")
		code, body := answer(h, uiRelayPrefix(h.run.ID, "code")+"/")
		for name, path := range map[string]string{
			"no run":    uiRelayPrefix(uuid.New(), "code") + "/",
			"no app":    uiRelayPrefix(h.run.ID, "other") + "/",
			"not yours": uiRelayPrefix(h.run.ID, "code") + "/",
		} {
			if c, b := answer(h, path); c != http.StatusNotFound || c != code || b != body {
				t.Errorf("%s = %d %s, want the one 404 %d %s", name, c, b, code, body)
			}
		}
		plain, _ := inboundHarness(t)
		plain.store.putEffectivePolicy(plain.run.ID, types.RunPolicySpec{MinConfinementClass: types.CC2,
			UIApps: []types.UIApp{{Name: "code", Port: uiTestPort}}})
		if c, _ := answer(plain, uiRelayPrefix(plain.run.ID, "code")+"/"); c != http.StatusNotFound {
			t.Errorf("an app that is not inbound = %d, want 404", c)
		}
		if !h.audit.hasDataValue("reason", inboundDenyNotFound) {
			t.Errorf("no inbound.deny not_found; reasons: %s", h.audit.dataReasons())
		}
	})

	t.Run("a background run's inbound app answers a token", func(t *testing.T) {
		h, _ := inboundHarness(t)
		h.run.Experience = types.ExperienceBackground
		h.store.putRun(h.run)
		if rec := h.call("wdn_alice", nil); rec.Code != http.StatusOK {
			t.Fatalf("call = %d %s, want 200", rec.Code, rec.Body.String())
		}
	})
}

// TestUIGateway_InboundRefusalsAreInboundDenies: a call to a run that is not running, or is kept, is refused
// before it is admitted (inbound.deny not_running, never inbound.allow); a profile that denies interactive
// sessions is inbound.deny unit_denies; and a bearer that proved no one is recorded with no actor.
func TestUIGateway_InboundRefusalsAreInboundDenies(t *testing.T) {
	for name, end := range map[string]func(run *types.AgentRun){
		"completed": func(run *types.AgentRun) { run.State = types.RunCompleted },
		"kept":      func(run *types.AgentRun) { at := time.Now(); run.LostAt = &at },
	} {
		t.Run("a "+name+" run is not_running", func(t *testing.T) {
			h, _ := inboundHarness(t)
			end(&h.run)
			h.store.putRun(h.run)
			if rec := h.call("wdn_alice", nil); rec.Code != http.StatusConflict || respondedReason(t, rec) != reasonUIGatewayNotRunning {
				t.Fatalf("call = %d %s, want 409 %s", rec.Code, rec.Body.String(), reasonUIGatewayNotRunning)
			}
			if rows := h.audit.auditRows("inbound.deny", "denied"); len(rows) != 1 || rows[0].Actor != h.owner || !h.audit.hasDataValue("reason", inboundDenyNotRunning) {
				t.Errorf("inbound.deny rows = %+v, want one not_running by %s", rows, h.owner)
			}
			if rows := h.audit.auditRows("inbound.allow", "success"); len(rows) != 0 {
				t.Errorf("inbound.allow rows = %+v, want none", rows)
			}
		})
	}

	// A cookie session, and a token's session cached while the run was running, hold no state check of their
	// own: the run's state is read before the call is admitted (#3775).
	for name, end := range map[string]func(run *types.AgentRun){
		"completed": func(run *types.AgentRun) { run.State = types.RunCompleted },
		"kept":      func(run *types.AgentRun) { at := time.Now(); run.LostAt = &at },
	} {
		wantRefused := func(t *testing.T, h *uiHarness, rec *httptest.ResponseRecorder, allows int) {
			t.Helper()
			if rec.Code != http.StatusConflict || respondedReason(t, rec) != reasonUIGatewayNotRunning {
				t.Fatalf("call = %d %s, want 409 %s", rec.Code, rec.Body.String(), reasonUIGatewayNotRunning)
			}
			if rows := h.audit.auditRows("inbound.deny", "denied"); len(rows) != 1 || rows[0].Actor != h.owner || !h.audit.hasDataValue("reason", inboundDenyNotRunning) {
				t.Errorf("inbound.deny rows = %+v, want one not_running by %s", rows, h.owner)
			}
			if rows := h.audit.auditRows("inbound.allow", "success"); len(rows) != allows {
				t.Errorf("inbound.allow rows = %+v, want %d", rows, allows)
			}
		}
		t.Run("a cookie session to a "+name+" run is not_running", func(t *testing.T) {
			h, _ := inboundHarness(t)
			end(&h.run)
			h.store.putRun(h.run)
			now := h.clock.now()
			cookie := &http.Cookie{Name: uiCookieName, Value: h.srv.encodeUISession(uiSession{Run: h.run.ID, App: "code", Port: uiTestPort,
				Principal: h.owner, Expires: now.Add(time.Hour).Unix(), IssuedAt: now.Unix(), AuthorizedAt: now.Unix(), Inbound: true})}
			wantRefused(t, h, h.relay("/", cookie, nil), 0)
		})
		t.Run("a cached token session to a run since "+name+" is not_running", func(t *testing.T) {
			h, _ := inboundHarness(t)
			if rec := h.call("wdn_alice", nil); rec.Code != http.StatusOK {
				t.Fatalf("call while running = %d %s, want 200", rec.Code, rec.Body.String())
			}
			end(&h.run)
			h.store.putRun(h.run)
			wantRefused(t, h, h.call("wdn_alice", nil), 1)
		})
	}

	t.Run("a profile denying interactive sessions is unit_denies", func(t *testing.T) {
		h, _ := inboundHarness(t)
		unit := types.GovernanceUnit{ID: uuid.New(), Name: "no-interactive", Limits: types.GovernanceLimits{DenyInteractive: true}}
		h.store.profiles = []types.GovernanceUnit{unit}
		h.run.UnitID = &unit.ID
		h.store.putRun(h.run)
		if rec := h.call("wdn_alice", nil); rec.Code != http.StatusForbidden {
			t.Fatalf("call = %d %s, want 403", rec.Code, rec.Body.String())
		}
		if !h.audit.hasDataValue("reason", inboundDenyUnitDenies) {
			t.Errorf("no inbound.deny unit_denies; reasons: %s", h.audit.dataReasons())
		}
		if n := len(h.audit.auditRows("inbound.allow", "success")) + len(h.audit.auditRows("ui.authorize", "denied")); n != 0 {
			t.Errorf("%d inbound.allow or ui.authorize rows beside the inbound.deny; actions: %v", n, h.audit.actions())
		}
	})

	// A store that cannot answer is no verdict on the caller: 503 run_unreadable, and no inbound.deny row.
	t.Run("a run or policy that cannot be read is 503 and no row", func(t *testing.T) {
		h, _ := inboundHarness(t)
		h.srv.cfg.Store.(*uiTokenStore).failReads(errors.New("connection refused"))
		if rec := h.call("wdn_alice", nil); rec.Code != http.StatusServiceUnavailable || respondedReason(t, rec) != reasonRunUnreadable {
			t.Fatalf("call = %d %s, want 503 %s", rec.Code, rec.Body.String(), reasonRunUnreadable)
		}
		if rows := h.audit.auditRows("inbound.deny", "denied"); len(rows) != 0 {
			t.Errorf("inbound.deny rows = %+v, want none", rows)
		}
		h.srv.cfg.Store.(*uiTokenStore).failReads(nil)
		if rec := h.call("wdn_alice", nil); rec.Code != http.StatusOK {
			t.Fatalf("call after the store answers = %d %s, want 200", rec.Code, rec.Body.String())
		}
	})

	t.Run("a run the store does not hold is 404 inbound_not_found", func(t *testing.T) {
		h, _ := inboundHarness(t)
		h.srv.cfg.Store.(*uiTokenStore).runErr = store.ErrNotFound
		if rec := h.call("wdn_alice", nil); rec.Code != http.StatusNotFound || respondedReason(t, rec) != reasonInboundNotFound {
			t.Fatalf("call = %d %s, want 404 %s", rec.Code, rec.Body.String(), reasonInboundNotFound)
		}
		if !h.audit.hasDataValue("reason", inboundDenyNotFound) {
			t.Errorf("no inbound.deny not_found; reasons: %s", h.audit.dataReasons())
		}
	})

	t.Run("a bearer that proved no one has no actor", func(t *testing.T) {
		h, _ := inboundHarness(t)
		if rec := h.call("wdn_nobody", nil); rec.Code != http.StatusUnauthorized {
			t.Fatalf("call = %d %s, want 401", rec.Code, rec.Body.String())
		}
		if rows := h.audit.auditRows("inbound.deny", "denied"); len(rows) != 1 || rows[0].Actor != "" {
			t.Errorf("inbound.deny rows = %+v, want one with actor \"\"", rows)
		}
	})
}

// TestUIGateway_InboundRateLimit: past the run's bucket a call is 429 with Retry-After, and audited.
func TestUIGateway_InboundRateLimit(t *testing.T) {
	h, _ := inboundHarness(t)
	for range int(inboundRunBurst) {
		h.srv.uiInbound.take(h.run.ID, "", h.clock.now(), "")
	}
	rec := h.call("wdn_alice", nil)
	if rec.Code != http.StatusTooManyRequests || respondedReason(t, rec) != reasonInboundRateLimited || rec.Header().Get("Retry-After") != "1" {
		t.Fatalf("call = %d %s, want 429 %s with Retry-After 1", rec.Code, rec.Body.String(), reasonInboundRateLimited)
	}
	if !h.audit.hasDataValue("reason", inboundDenyRateLimited) {
		t.Errorf("no inbound.deny rate_limited; reasons: %s", h.audit.dataReasons())
	}
	if !h.audit.hasDataValue("limit", "run") {
		t.Errorf("the refusal's row does not say the run's bucket refused; reasons: %s", h.audit.dataReasons())
	}
	h.clock.advance(time.Second)
	if rec := h.call("wdn_alice", nil); rec.Code != http.StatusOK {
		t.Fatalf("a second later = %d %s, want 200", rec.Code, rec.Body.String())
	}
}

// TestUIGateway_InboundRunBucketIsSharedByCallers: callers who are each far under their own limit still share
// the run's bucket, and the refusal that comes when it is empty names the run's.
func TestUIGateway_InboundRunBucketIsSharedByCallers(t *testing.T) {
	h, _ := inboundHarness(t)
	for i := range int(inboundRunBurst) {
		if refused, _ := h.srv.uiInbound.take(h.run.ID, fmt.Sprintf("p%d", i), h.clock.now(), ""); refused != "" {
			t.Fatalf("call %d from its own caller was refused by %q within the run's burst", i+1, refused)
		}
	}
	if refused, _ := h.srv.uiInbound.take(h.run.ID, "p-last", h.clock.now(), ""); refused != "run" {
		t.Errorf("a call past the run's burst, from a caller with a full bucket, was refused by %q, want \"run\"", refused)
	}
}

// TestUIGateway_InboundRunRefusalChargesTheCaller: a caller who keeps calling a run at its limit spends their own
// bucket on each refusal, so after a burst's worth they meet their own limit on any other run (#3766).
func TestUIGateway_InboundRunRefusalChargesTheCaller(t *testing.T) {
	h, _ := inboundHarness(t)
	for i := range int(inboundRunBurst) {
		if refused, _ := h.srv.uiInbound.take(h.run.ID, fmt.Sprintf("p%d", i), h.clock.now(), ""); refused != "" {
			t.Fatalf("call %d was refused by %q within the run's burst", i+1, refused)
		}
	}
	for range int(inboundCallerBurst) {
		if refused, _ := h.srv.uiInbound.take(h.run.ID, "bob", h.clock.now(), ""); refused != "run" {
			t.Fatalf("a call on the empty run was refused by %q, want \"run\"", refused)
		}
	}
	if refused, _ := h.srv.uiInbound.take(uuid.New(), "bob", h.clock.now(), ""); refused != "caller" {
		t.Errorf("bob's call on another run after a burst of run refusals was refused by %q, want \"caller\"", refused)
	}
	if refused, _ := h.srv.uiInbound.take(uuid.New(), "carol", h.clock.now(), ""); refused != "" {
		t.Errorf("carol's call on another run was refused by %q, want none", refused)
	}
}

// TestInboundTake_CallerRefusalSpendsNothingFromTheRun: a caller over their own limit is refused by their own
// bucket and takes nothing from the run's callers; this was so before and stays so.
func TestInboundTake_CallerRefusalSpendsNothingFromTheRun(t *testing.T) {
	h, _ := inboundHarness(t)
	for range int(inboundCallerBurst) {
		if refused, _ := h.srv.uiInbound.take(uuid.New(), "bob", h.clock.now(), ""); refused != "" {
			t.Fatal("a caller's first calls, each on its own run, were refused")
		}
	}
	runBucket := func() float64 {
		h.srv.uiInbound.mu.Lock()
		defer h.srv.uiInbound.mu.Unlock()
		return refill(&h.srv.uiInbound.buckets, h.run.ID, h.clock.now(), inboundRunRatePerSec, inboundRunBurst).tokens
	}
	before := runBucket()
	if refused, _ := h.srv.uiInbound.take(h.run.ID, "bob", h.clock.now(), ""); refused != "caller" {
		t.Fatalf("a call from a caller with an empty bucket was refused by %q, want \"caller\"", refused)
	}
	if after := runBucket(); after != before {
		t.Errorf("the run's bucket went from %v to %v, want it unchanged", before, after)
	}
}

// TestUIGateway_InboundBothBucketsEmptyNamesTheRun: when a call finds the run's bucket and its own caller's both
// empty, the refusal names the run's, which is checked first.
func TestUIGateway_InboundBothBucketsEmptyNamesTheRun(t *testing.T) {
	h, _ := inboundHarness(t)
	for i := range int(inboundRunBurst) {
		principal := "bob"
		if i >= int(inboundCallerBurst) {
			principal = fmt.Sprintf("p%d", i)
		}
		if refused, _ := h.srv.uiInbound.take(h.run.ID, principal, h.clock.now(), ""); refused != "" {
			t.Fatalf("call %d was refused by %q within both bursts", i+1, refused)
		}
	}
	if refused, _ := h.srv.uiInbound.take(h.run.ID, "bob", h.clock.now(), ""); refused != "run" {
		t.Errorf("a call with both buckets empty was refused by %q, want \"run\"", refused)
	}
}

// TestUIGateway_InboundCallerRateLimit: a caller who spreads calls over many runs is bound by their own
// bucket, however full each run's is; another caller, and the run's own bucket, are untouched by it.
func TestUIGateway_InboundCallerRateLimit(t *testing.T) {
	h, _ := inboundHarness(t, "user:bob")
	for range int(inboundCallerBurst) {
		if refused, _ := h.srv.uiInbound.take(uuid.New(), "bob", h.clock.now(), ""); refused != "" {
			t.Fatal("a caller's first calls, each on its own run, were refused")
		}
	}
	rec := h.call("wdn_bob", nil)
	if rec.Code != http.StatusTooManyRequests || respondedReason(t, rec) != reasonInboundRateLimited || rec.Header().Get("Retry-After") != "1" {
		t.Fatalf("bob's call = %d %s, want 429 %s with Retry-After 1", rec.Code, rec.Body.String(), reasonInboundRateLimited)
	}
	if !h.audit.hasDataValue("reason", inboundDenyRateLimited) {
		t.Errorf("no inbound.deny rate_limited; reasons: %s", h.audit.dataReasons())
	}
	if !h.audit.hasDataValue("limit", "caller") {
		t.Errorf("the refusal's row does not say the caller's bucket refused; reasons: %s", h.audit.dataReasons())
	}
	if rec := h.call("wdn_alice", nil); rec.Code != http.StatusOK {
		t.Fatalf("alice's call = %d %s, want 200: bob's bucket is not hers", rec.Code, rec.Body.String())
	}
	h.clock.advance(time.Second)
	if rec := h.call("wdn_bob", nil); rec.Code != http.StatusOK {
		t.Fatalf("bob a second later = %d %s, want 200", rec.Code, rec.Body.String())
	}
}

// TestUIGateway_InboundRateLimitReadsNoRun: a request the buckets refuse costs no store read; each one they
// admit reads its run once, for the state check.
func TestUIGateway_InboundRateLimitReadsNoRun(t *testing.T) {
	h := inboundHarnessOn(t, okBackend())
	ts := h.srv.cfg.Store.(*uiTokenStore)
	req := httptest.NewRequest(http.MethodGet, uiRelayPrefix(h.run.ID, "code")+"/", nil)
	sess := uiSession{Run: h.run.ID, App: "code", Port: uiTestPort, Principal: "bob", Inbound: true, tokenID: uuid.New(),
		SandboxRef: h.run.SandboxRef}
	from := ts.runReadCount()
	for i := range int(inboundCallerBurst) {
		if !h.srv.admitInbound(httptest.NewRecorder(), req, sess) {
			t.Fatalf("call %d within the burst was refused", i+1)
		}
	}
	if got := ts.runReadCount() - from; got != int(inboundCallerBurst) {
		t.Fatalf("%d admitted calls read the run %d times, want once each", int(inboundCallerBurst), got)
	}
	for range 10 {
		if rec := httptest.NewRecorder(); h.srv.admitInbound(rec, req, sess) || rec.Code != http.StatusTooManyRequests {
			t.Fatalf("a call past the burst = %d %s, want 429", rec.Code, rec.Body.String())
		}
	}
	if got := ts.runReadCount() - from; got != int(inboundCallerBurst) {
		t.Errorf("10 refused calls read the run %d times, want none", got-int(inboundCallerBurst))
	}
}

// TestUIGateway_InboundOwnerPageLoadsSpareTheCallerBucket: a cookie session (a person through the entry rule,
// the owner here) is charged to its run's bucket only, not to the caller bucket inbound tokens share over
// every run; a token caller, the same person's included, still is bound by it (#3792).
func TestUIGateway_InboundOwnerPageLoadsSpareTheCallerBucket(t *testing.T) {
	h := inboundHarnessOn(t, okBackend())
	runs := [2]types.AgentRun{}
	for i := range runs {
		runs[i] = types.AgentRun{ID: uuid.New(), CreatedBy: h.owner, State: types.RunRunning, SandboxRef: "sandbox-other"}
		h.store.putRun(runs[i])
	}
	req := httptest.NewRequest(http.MethodGet, uiRelayPrefix(h.run.ID, "code")+"/", nil)
	page := uiSession{Run: h.run.ID, App: "code", Port: uiTestPort, Principal: h.owner, Inbound: true}
	for i := range int(inboundRunBurst) {
		if !h.srv.admitInbound(httptest.NewRecorder(), req, page) {
			t.Fatalf("the owner's page load %d was refused within the run's burst", i+1)
		}
	}
	token := uiSession{Run: runs[0].ID, App: "code", Port: uiTestPort, Principal: h.owner, Inbound: true, tokenID: uuid.New()}
	for i := range int(inboundCallerBurst) {
		if !h.srv.admitInbound(httptest.NewRecorder(), req, token) {
			t.Fatalf("the owner's token call %d on another run was refused: the page loads spent its bucket", i+1)
		}
	}
	token.Run = runs[1].ID // a run whose own bucket is full: only the caller bucket can refuse
	rec := httptest.NewRecorder()
	if h.srv.admitInbound(rec, req, token) || rec.Code != http.StatusTooManyRequests {
		t.Fatalf("a token caller past its burst = %d %s, want 429", rec.Code, rec.Body.String())
	}
}

// TestUIGateway_HostModeCrossSite: in host mode a session request from another site is refused unless it
// is a top-level navigation, and an Origin must be the request's own; path mode is unchanged.
func TestUIGateway_HostModeCrossSite(t *testing.T) {
	other := "https://" + uuid.NewString() + ".ui.example.com"
	for _, tc := range []struct {
		name    string
		host    bool
		headers map[string]string
		want    int
	}{
		{"a sibling run's WebSocket", true, map[string]string{"Sec-Fetch-Site": "same-site", "Sec-Fetch-Mode": "websocket", "Origin": other}, http.StatusForbidden},
		{"a sibling run's fetch", true, map[string]string{"Sec-Fetch-Site": "same-site", "Sec-Fetch-Mode": "cors", "Sec-Fetch-Dest": "empty"}, http.StatusForbidden},
		{"a foreign Origin with no fetch metadata", true, map[string]string{"Origin": other}, http.StatusForbidden},
		{"a top-level navigation from a link", true, map[string]string{"Sec-Fetch-Site": "cross-site", "Sec-Fetch-Mode": "navigate", "Sec-Fetch-Dest": "document"}, http.StatusOK},
		{"its own page's fetch", true, map[string]string{"Sec-Fetch-Site": "same-origin", "Origin": "https://{run}.ui.example.com"}, http.StatusOK},
		{"a client with no fetch metadata", true, nil, http.StatusOK},
		{"path mode is unchanged", false, map[string]string{"Sec-Fetch-Site": "same-site", "Sec-Fetch-Mode": "websocket", "Origin": other}, http.StatusOK},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newUIHarness(t, okBackend())
			host := "ui.example.com"
			if tc.host {
				h.srv.cfg.UIOriginTemplate = "https://{run}.ui.example.com"
				host = h.run.ID.String() + ".ui.example.com"
			}
			now := time.Now()
			cookie := &http.Cookie{Name: uiCookieName, Value: h.srv.encodeUISession(uiSession{Run: h.run.ID, App: "code", Port: uiTestPort,
				Principal: h.owner, Expires: now.Add(time.Hour).Unix(), IssuedAt: now.Unix(), AuthorizedAt: now.Unix()})}
			rec := h.relay("/", cookie, func(r *http.Request) {
				r.Host = host
				for k, v := range tc.headers {
					r.Header.Set(k, strings.ReplaceAll(v, "{run}", h.run.ID.String()))
				}
			})
			if rec.Code != tc.want {
				t.Fatalf("relay = %d %s, want %d", rec.Code, rec.Body.String(), tc.want)
			}
			if tc.want == http.StatusForbidden && (respondedReason(t, rec) != reasonUIGatewayCrossSite || !h.audit.hasDataValue("reason", inboundDenyCrossSite)) {
				t.Errorf("refusal = %s, reasons %s; want %s audited cross_site", rec.Body.String(), h.audit.dataReasons(), reasonUIGatewayCrossSite)
			}
		})
	}
}

// TestUIGateway_RunnerOfflineIs503: an exec the runner cannot take because it is offline is a retryable
// 503 runner_offline, not a 502.
func TestUIGateway_RunnerOfflineIs503(t *testing.T) {
	h := newUIHarness(t, okBackend())
	cookie := h.openSession()
	h.runner.execFn = func(spec runner.ExecSpec) (*runner.ExecSession, error) {
		if spec.Argv[0] == "sh" {
			return &runner.ExecSession{Wait: func() (int, error) { return 0, nil }}, nil
		}
		return nil, runner.ErrRunnerOffline
	}
	rec := h.relay("/", cookie, nil)
	if rec.Code != http.StatusServiceUnavailable || respondedReason(t, rec) != string(placement.ReasonRunnerOffline) {
		t.Fatalf("relay = %d %s, want 503 %s", rec.Code, rec.Body.String(), placement.ReasonRunnerOffline)
	}
}

// TestUIGateway_HealthzPublishesInboundTemplate: an API client is told where to call an inbound app.
func TestUIGateway_HealthzPublishesInboundTemplate(t *testing.T) {
	h := newUIHarness(t, okBackend())
	if got := h.srv.uiSandboxHealthz()["inbound_url_template"]; got != "https://ui.example.com/r/{run}/{app}/" {
		t.Fatalf("inbound_url_template = %v", got)
	}
	h.srv.cfg.UIOriginTemplate = "https://{run}.ui.example.com"
	if got := h.srv.uiSandboxHealthz()["inbound_url_template"]; got != "https://{run}.ui.example.com/r/{run}/{app}/" {
		t.Fatalf("host-mode inbound_url_template = %v", got)
	}
}

// uiSponsorGate is a revocation store that also answers whose identity is deactivated
// (oidc.IdentityRevocations), as the sponsor check of a service identity's token asks it.
type uiSponsorGate struct {
	mu          sync.Mutex
	deactivated string
}

func (g *uiSponsorGate) IsSessionRevoked(context.Context, string, string, time.Time) (bool, error) {
	return false, nil
}
func (g *uiSponsorGate) RevokeSub(context.Context, string) error { return nil }
func (g *uiSponsorGate) RevokeAll(context.Context) error         { return nil }
func (g *uiSponsorGate) SessionStatus(_ context.Context, sub, _ string, _ oidc.Issue, _ int64) (oidc.SessionStatus, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if sub == g.deactivated {
		return oidc.SessionDeactivated, nil
	}
	return oidc.SessionLive, nil
}

func (g *uiSponsorGate) deactivate(sub string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.deactivated = sub
}

// uiServiceTokenStore is uiTokenStore with one service identity, si; only GetServiceIdentity is asked of it.
type uiServiceTokenStore struct {
	*uiTokenStore
	store.ServiceIdentityStore
	si types.ServiceIdentity
}

func (s *uiServiceTokenStore) GetServiceIdentity(context.Context, string) (types.ServiceIdentity, error) {
	return s.si, nil
}

// uiDenyGate is safeRecorder whose inbound.deny writes, once held, wait until the test ends: an audit sink
// that has stopped answering, which a stream's close must not wait on.
type uiDenyGate struct {
	*safeRecorder
	mu   sync.Mutex
	held chan struct{}
}

func (g *uiDenyGate) Record(ctx context.Context, ev types.AuditEvent) error {
	g.mu.Lock()
	held := g.held
	g.mu.Unlock()
	if held != nil && ev.Action == "inbound.deny" {
		<-held
	}
	return g.safeRecorder.Record(ctx, ev)
}

// hold holds every inbound.deny write from now until the test ends.
func (g *uiDenyGate) hold(t *testing.T) {
	held := make(chan struct{})
	t.Cleanup(func() { close(held) })
	g.mu.Lock()
	defer g.mu.Unlock()
	g.held = held
}

// awaitDenies is h's inbound.deny rows once there is one, or after 5 s: a stream writes its refusal's row
// after it closes.
func awaitDenies(h *uiHarness) []types.AuditEvent {
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(time.Millisecond) {
		if rows := h.audit.auditRows("inbound.deny", "denied"); len(rows) > 0 || time.Now().After(deadline) {
			return rows
		}
	}
}

// openInboundStream upgrades a connection to h's inbound app "code" with token and returns it with its
// reader, past the 101.
func openInboundStream(t *testing.T, h *uiHarness, gw *httptest.Server, token string) (net.Conn, *bufio.Reader) {
	t.Helper()
	conn, err := net.Dial("tcp", gw.Listener.Addr().String())
	if err != nil {
		t.Fatalf("dial gateway: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	req, err := http.NewRequest(http.MethodGet, gw.URL+uiRelayPrefix(h.run.ID, "code")+"/ws", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Connection", "Upgrade")
	req.Header.Set("Upgrade", "websocket")
	req.Header.Set("Authorization", "Bearer "+token)
	if err := req.Write(conn); err != nil {
		t.Fatalf("write upgrade request: %v", err)
	}
	br := bufio.NewReader(conn)
	resp, err := http.ReadResponse(br, req)
	if err != nil {
		t.Fatalf("read upgrade response: %v", err)
	}
	if resp.StatusCode != http.StatusSwitchingProtocols {
		t.Fatalf("upgrade = %d, want 101", resp.StatusCode)
	}
	return conn, br
}

// echoes reports whether the stream still carries a line both ways.
func echoes(conn net.Conn, br *bufio.Reader) bool {
	if _, err := conn.Write([]byte("ping\n")); err != nil {
		return false
	}
	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	line, err := br.ReadString('\n')
	return err == nil && line == "ping\n"
}

// closes reports whether the gateway closes the stream within 5 s, sent nothing.
func closes(conn net.Conn, br *bufio.Reader) bool {
	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	_, err := br.ReadString('\n')
	var ne net.Error
	return err != nil && !(errors.As(err, &ne) && ne.Timeout())
}

// TestUIGateway_InboundStreamIsReadmitted: a stream an inbound token upgraded is admitted again on an
// interval, so the token's revoke or expiry, or its service identity's sponsor being deactivated, closes it
// with the inbound.deny row a refused request gets. A token that keeps its authority keeps its stream.
func TestUIGateway_InboundStreamIsReadmitted(t *testing.T) {
	const every = 20 * time.Millisecond
	open := func(t *testing.T) (*uiHarness, *httptest.Server) {
		held := make(chan struct{})
		t.Cleanup(func() { close(held) })
		h := inboundHarnessOn(t, echoAfterUpgradeBackend(t, held), "service:payments")
		h.srv.uiInboundStreamEvery = every
		h.srv.sessionBudgets.test = ptr(time.Duration(0)) // a budget of 0 keeps the bound alone: today's timing
		gw := httptest.NewServer(h.gateway)
		t.Cleanup(gw.Close)
		return h, gw
	}
	tokens := func(h *uiHarness) *uiTokenStore { return h.srv.cfg.Store.(*uiTokenStore) }

	for name, end := range map[string]func(h *uiHarness){
		"revoked": func(h *uiHarness) {
			tokens(h).update("wdn_alice", func(tok *types.APIToken) { at := time.Now(); tok.RevokedAt = &at })
		},
		"expired": func(h *uiHarness) {
			tokens(h).update("wdn_alice", func(tok *types.APIToken) { at := time.Now(); tok.ExpiresAt = &at })
		},
	} {
		t.Run("a stream whose token is "+name+" closes", func(t *testing.T) {
			h, gw := open(t)
			conn, br := openInboundStream(t, h, gw, "wdn_alice")
			if !echoes(conn, br) {
				t.Fatal("the stream carried nothing before the token ended")
			}
			tok, err := tokens(h).GetAPITokenByRaw(context.Background(), "wdn_alice")
			if err != nil {
				t.Fatalf("read the token before it ends: %v", err)
			}
			end(h)
			if !closes(conn, br) {
				t.Fatal("the stream outlived its token")
			}
			// One row, naming who the stream was open for, though the token no longer proves it.
			rows := awaitDenies(h)
			if len(rows) != 1 || rows[0].Actor != h.owner || !h.audit.hasDataValue("reason", inboundDenyCredentialInvalid) ||
				!h.audit.hasDataValue("token_id", tok.ID.String()) {
				t.Errorf("inbound.deny rows = %+v, want one credential_invalid by %s for token %s", rows, h.owner, tok.ID)
			}
		})
	}

	t.Run("a service identity's stream closes when its sponsor is deactivated", func(t *testing.T) {
		h, gw := open(t)
		gate := &uiSponsorGate{}
		h.srv.cfg.SessionRevocations = gate
		ts := tokens(h)
		ts.update("wdn_svc", func(tok *types.APIToken) {
			*tok = types.APIToken{ID: uuid.New(), Principal: types.ServicePrincipalPrefix + "payments",
				Kind: types.APITokenKindInbound, CreatedAt: time.Now().Add(-time.Hour)}
		})
		h.srv.cfg.Store = &uiServiceTokenStore{uiTokenStore: ts, si: types.ServiceIdentity{
			Name: "payments", Sponsor: "dana", SponsorSince: time.Now().Add(-2 * time.Hour)}}
		conn, br := openInboundStream(t, h, gw, "wdn_svc")
		if !echoes(conn, br) {
			t.Fatal("the stream carried nothing before the sponsor left")
		}
		gate.deactivate("dana")
		if !closes(conn, br) {
			t.Fatal("the stream outlived its sponsor")
		}
		if awaitDenies(h); !h.audit.hasDataValue("reason", inboundDenyCredentialInvalid) {
			t.Errorf("no inbound.deny credential_invalid; reasons: %s", h.audit.dataReasons())
		}
	})

	// The profile arm of a request's re-assert reaches an open stream too: a profile changed to deny UI apps,
	// or interactive sessions, closes it at the next tick with the inbound.deny row a refused call gets.
	for name, limits := range map[string]types.GovernanceLimits{
		"deny_ui_apps":     {DenyUIApps: true},
		"deny_interactive": {DenyInteractive: true},
	} {
		t.Run("a stream closes when its run's profile comes to "+name, func(t *testing.T) {
			h, gw := open(t)
			unit := types.GovernanceUnit{ID: uuid.New(), Name: "walled"}
			setUnit := func(u types.GovernanceUnit) {
				h.store.sshMemStore.mu.Lock()
				defer h.store.sshMemStore.mu.Unlock()
				h.store.profiles = []types.GovernanceUnit{u}
			}
			setUnit(unit)
			h.run.UnitID = &unit.ID
			h.store.putRun(h.run)
			conn, br := openInboundStream(t, h, gw, "wdn_alice")
			if !echoes(conn, br) {
				t.Fatal("the stream carried nothing under a profile that allows inbound")
			}
			unit.Limits = limits
			setUnit(unit)
			if !closes(conn, br) {
				t.Fatal("the stream outlived the profile that now denies it")
			}
			if rows := awaitDenies(h); len(rows) != 1 || rows[0].Actor != h.owner ||
				!h.audit.hasDataValue("reason", inboundDenyUnitDenies) {
				t.Errorf("inbound.deny rows = %+v, want one unit_denies by %s", rows, h.owner)
			}
		})
	}

	// A lookup that cannot be made is no verdict on the token: the stream rides it out, and is closed, with a
	// row, only once the re-admission has been unanswerable for the staleness bound.
	lookupsFail := func(t *testing.T, h *uiHarness) {
		t.Helper()
		ts := tokens(h)
		from := ts.failLookups(errors.New("connection refused"))
		for deadline := time.Now().Add(5 * time.Second); ts.failedLookups() < from+2; time.Sleep(every) { // two: the first is recorded
			if time.Now().After(deadline) {
				t.Fatal("no re-admission was attempted while the store failed")
			}
		}
	}
	t.Run("a transient lookup failure keeps the stream", func(t *testing.T) {
		h, gw := open(t)
		conn, br := openInboundStream(t, h, gw, "wdn_alice")
		lookupsFail(t, h)
		tokens(h).failLookups(nil)
		time.Sleep(5 * every)
		if !echoes(conn, br) {
			t.Fatal("one unanswerable re-admission closed the stream")
		}
		if rows := h.audit.auditRows("inbound.deny", "denied"); len(rows) != 0 {
			t.Errorf("inbound.deny rows = %+v, want none", rows)
		}
	})
	t.Run("a failed read of the run keeps the stream", func(t *testing.T) {
		h, gw := open(t)
		conn, br := openInboundStream(t, h, gw, "wdn_alice")
		tokens(h).failReads(errors.New("connection refused"))
		time.Sleep(5 * every)
		tokens(h).failReads(nil)
		time.Sleep(5 * every)
		if !echoes(conn, br) {
			t.Fatal("a store blip on the run read closed the stream")
		}
		if rows := h.audit.auditRows("inbound.deny", "denied"); len(rows) != 0 {
			t.Errorf("inbound.deny rows = %+v, want none", rows)
		}
	})
	t.Run("reads of the run failing past the bound close the stream with a run_unreadable row", func(t *testing.T) {
		h, gw := open(t)
		conn, br := openInboundStream(t, h, gw, "wdn_alice")
		tokens(h).failReads(errors.New("connection refused"))
		time.Sleep(5 * every) // the first unanswerable re-admission is recorded, and rides out
		if !echoes(conn, br) {
			t.Fatal("one unanswerable re-admission closed the stream")
		}
		h.clock.advance(inboundResolveTTL)
		if !closes(conn, br) {
			t.Fatal("the stream outlived re-admissions unanswerable past the bound")
		}
		if rows := awaitDenies(h); len(rows) != 1 || rows[0].Actor != h.owner ||
			!h.audit.hasDataValue("reason", reasonRunUnreadable) || h.audit.hasDataValue("reason", inboundDenyNotFound) {
			t.Errorf("inbound.deny rows = %+v, want one run_unreadable by %s and no not_found", rows, h.owner)
		}
	})
	// The budget only lengthens the bound: with 400 ms (wall clock) and the rig clock past inboundResolveTTL, the
	// stream outlives the stale bound and closes with the same row once the budget has run.
	t.Run("a budget outlives the stale bound and then ends the stream with the same row", func(t *testing.T) {
		h, gw := open(t)
		h.srv.sessionBudgets.test, h.srv.sessionBudgets.retry = ptr(400*time.Millisecond), 10*time.Millisecond
		conn, br := openInboundStream(t, h, gw, "wdn_alice")
		tokens(h).failReads(errors.New("connection refused"))
		failedAt := time.Now()
		time.Sleep(5 * every) // the first unanswerable re-admission opens the window
		h.clock.advance(inboundResolveTTL)
		if !closes(conn, br) {
			t.Fatal("the stream outlived its budget")
		}
		if d := time.Since(failedAt); d < 400*time.Millisecond {
			t.Fatalf("the stream closed %v after its first unanswered check, inside its 400 ms budget", d)
		}
		if rows := awaitDenies(h); len(rows) != 1 || !h.audit.hasDataValue("reason", reasonRunUnreadable) {
			t.Errorf("inbound.deny rows = %+v, want one run_unreadable", rows)
		}
	})
	// A run that is gone is a verdict: the stream ends at the next re-admission under any budget, with a not_found
	// row. A run read that fails some other way still rides.
	t.Run("a deleted run ends the stream at once with a not_found row", func(t *testing.T) {
		h, gw := open(t)
		h.srv.sessionBudgets.test = ptr(time.Hour)
		conn, br := openInboundStream(t, h, gw, "wdn_alice")
		tokens(h).failReads(errors.New("connection refused"))
		time.Sleep(5 * every)
		h.clock.advance(inboundResolveTTL)
		time.Sleep(5 * every)
		if !echoes(conn, br) {
			t.Fatal("a run read that failed closed the stream under an hour's budget")
		}
		tokens(h).failReads(nil)
		h.store.dropRun(h.run.ID)
		if !closes(conn, br) {
			t.Fatal("the stream outlived its deleted run")
		}
		if rows := awaitDenies(h); len(rows) != 1 || !h.audit.hasDataValue("reason", inboundDenyNotFound) {
			t.Errorf("inbound.deny rows = %+v, want one not_found", rows)
		}
	})
	t.Run("lookups failing past the bound close the stream with a row", func(t *testing.T) {
		h, gw := open(t)
		conn, br := openInboundStream(t, h, gw, "wdn_alice")
		lookupsFail(t, h)
		h.clock.advance(inboundResolveTTL)
		if !closes(conn, br) {
			t.Fatal("the stream outlived re-admissions unanswerable past the bound")
		}
		if rows := awaitDenies(h); len(rows) != 1 || rows[0].Actor != h.owner ||
			!h.audit.hasDataValue("reason", reasonTokenLookupUnavailable) {
			t.Errorf("inbound.deny rows = %+v, want one token_lookup_unavailable by %s", rows, h.owner)
		}
	})

	t.Run("reads of the run's profile failing past the bound close the stream with a run_unreadable row", func(t *testing.T) {
		h, gw := open(t)
		unit := types.GovernanceUnit{ID: uuid.New(), Name: "walled"}
		h.store.profiles = []types.GovernanceUnit{unit}
		h.run.UnitID = &unit.ID
		h.store.putRun(h.run)
		conn, br := openInboundStream(t, h, gw, "wdn_alice")
		if !echoes(conn, br) {
			t.Fatal("the stream carried nothing before the profile became unreadable")
		}
		h.store.sshMemStore.mu.Lock()
		h.store.profilesErr = errors.New("connection refused")
		h.store.sshMemStore.mu.Unlock()
		time.Sleep(5 * every) // the first unanswerable re-admission is recorded, and rides out
		if !echoes(conn, br) {
			t.Fatal("one unreadable profile closed the stream")
		}
		h.clock.advance(inboundResolveTTL)
		if !closes(conn, br) {
			t.Fatal("the stream outlived re-admissions unanswerable past the bound")
		}
		if rows := awaitDenies(h); len(rows) != 1 || rows[0].Actor != h.owner ||
			!h.audit.hasDataValue("reason", reasonRunUnreadable) || h.audit.hasDataValue("reason", reasonTokenLookupUnavailable) {
			t.Errorf("inbound.deny rows = %+v, want one run_unreadable by %s and no token_lookup_unavailable", rows, h.owner)
		}
	})

	// The bound runs from the last check that confirmed the stream, here the lookup of the session it opened
	// on (cached), not from the first that failed.
	t.Run("lookups failing close the stream a bound after its last good check, not after the first failure", func(t *testing.T) {
		h, gw := open(t)
		if _, ok := h.srv.inboundTokenSession(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, uiRelayPrefix(h.run.ID, "code")+"/", nil),
			h.run.ID, "code", "wdn_alice"); !ok {
			t.Fatal("the token was not admitted")
		}
		h.clock.advance(inboundResolveTTL / 2)
		ts := tokens(h)
		from := ts.failLookups(errors.New("connection refused"))
		conn, br := openInboundStream(t, h, gw, "wdn_alice") // on the cached session
		for deadline := time.Now().Add(5 * time.Second); ts.failedLookups() < from+1; time.Sleep(every) {
			if time.Now().After(deadline) {
				t.Fatal("no re-admission was attempted while the store failed")
			}
		}
		if !echoes(conn, br) {
			t.Fatal("a failure inside the bound closed the stream")
		}
		h.clock.advance(inboundResolveTTL / 2) // the bound after the good check; half of it after the first failure
		if !closes(conn, br) {
			t.Fatal("the stream outlived its last good check by the bound")
		}
		if rows := awaitDenies(h); len(rows) != 1 || !h.audit.hasDataValue("reason", reasonTokenLookupUnavailable) {
			t.Errorf("inbound.deny rows = %+v, want one token_lookup_unavailable", rows)
		}
	})

	// A check that never answers holds no stream past the bound, inboundResolveTTL plus one tick after its last
	// good check: the tick closes it with the check in flight. A tick costs nothing on the test clock, so here the
	// bound is inboundResolveTTL to the second. The last good check is the lookup of the session the stream opened
	// on, a cached session's included: a stream opened half a bound after that lookup still ends a bound after
	// it, not a bound after the open.
	for name, cachedFor := range map[string]time.Duration{"a fresh session": 0, "a session cached half a bound": inboundResolveTTL / 2} {
		t.Run("a token lookup that never answers closes a stream on "+name+" a bound after its lookup", func(t *testing.T) {
			h, gw := open(t)
			ts := tokens(h)
			var conn net.Conn
			var br *bufio.Reader
			if cachedFor > 0 {
				if _, ok := h.srv.inboundTokenSession(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, uiRelayPrefix(h.run.ID, "code")+"/", nil),
					h.run.ID, "code", "wdn_alice"); !ok {
					t.Fatal("the token was not admitted")
				}
				h.clock.advance(cachedFor)
				ts.hangLookups(t)
				conn, br = openInboundStream(t, h, gw, "wdn_alice") // on the cached session: no lookup
			} else {
				conn, br = openInboundStream(t, h, gw, "wdn_alice")
				if !echoes(conn, br) {
					t.Fatal("the stream carried nothing before the store hung")
				}
				ts.hangLookups(t)
			}
			for deadline := time.Now().Add(5 * time.Second); ts.hungLookups() == 0; time.Sleep(every) {
				if time.Now().After(deadline) {
					t.Fatal("no re-admission was attempted while the store hung")
				}
			}
			h.clock.advance(inboundResolveTTL - cachedFor - 2*time.Second)
			time.Sleep(5 * every)
			if !echoes(conn, br) {
				t.Fatal("a check in flight inside the bound closed the stream")
			}
			h.clock.advance(2 * time.Second)
			if !closes(conn, br) {
				t.Fatal("the stream outlived its last good check by the bound")
			}
			if rows := awaitDenies(h); len(rows) != 1 || rows[0].Actor != h.owner ||
				!h.audit.hasDataValue("reason", reasonTokenLookupUnavailable) {
				t.Errorf("inbound.deny rows = %+v, want one token_lookup_unavailable by %s", rows, h.owner)
			}
		})
	}

	t.Run("a refusal closes the stream though the write of its row hangs", func(t *testing.T) {
		h, gw := open(t)
		gate := &uiDenyGate{safeRecorder: h.audit}
		h.srv.cfg.Audit = gate
		conn, br := openInboundStream(t, h, gw, "wdn_alice")
		if !echoes(conn, br) {
			t.Fatal("the stream carried nothing before the token was revoked")
		}
		gate.hold(t)
		tokens(h).update("wdn_alice", func(tok *types.APIToken) { at := time.Now(); tok.RevokedAt = &at })
		if !closes(conn, br) {
			t.Fatal("the stream's close waited on its refusal's audit write")
		}
	})

	t.Run("a stream whose token keeps its authority stays open", func(t *testing.T) {
		h, gw := open(t)
		conn, br := openInboundStream(t, h, gw, "wdn_alice")
		for range 4 { // two bounds' worth of time: each check that admits the stream moves its bound on
			h.clock.advance(inboundResolveTTL / 2)
			time.Sleep(5 * every)
		}
		if !echoes(conn, br) {
			t.Fatal("a stream with a live token closed across the re-admissions")
		}
		if reasons := h.audit.dataReasons(); strings.Contains(reasons, inboundDenyCredentialInvalid) {
			t.Errorf("a live token was refused: %s", reasons)
		}
	})
}

// TestUIGateway_InboundSessionDropsOnWrite: a token's cached session ends at once with a successful write to a
// policy, a governance profile or a permission grant, so the next call meets the profile as it stands; a
// read, a write that failed and a POST that writes nothing leave it.
func TestUIGateway_InboundSessionDropsOnWrite(t *testing.T) {
	for _, tc := range []struct {
		method, path string
		status       int
		drops        bool
	}{
		{http.MethodPost, "/api/v1/policies", http.StatusCreated, true},
		{http.MethodPut, "/api/v1/policies/" + uuid.NewString(), http.StatusOK, true},
		{http.MethodDelete, "/api/v1/policies/" + uuid.NewString(), http.StatusNoContent, true},
		{http.MethodPut, "/api/v1/governance/units/" + uuid.NewString(), http.StatusOK, true},
		{http.MethodPost, "/api/v1/governance/memberships", http.StatusAccepted, true},
		{http.MethodPost, "/api/v1/governance/changes/" + uuid.NewString() + "/approve", http.StatusOK, true},
		{http.MethodPost, "/api/v1/governance/restrictions", http.StatusCreated, true},
		{http.MethodPut, "/api/v1/governance/boundary", http.StatusOK, true},
		{http.MethodPost, "/api/v1/permissions/grants", http.StatusCreated, true},
		{http.MethodDelete, "/api/v1/permissions/grants/" + uuid.NewString(), http.StatusNoContent, true},
		{http.MethodPut, "/api/v1/permissions/enforcement", http.StatusOK, true},
		{http.MethodPut, "/api/v1/permissions/availability/agent/codex", http.StatusOK, true},
		{http.MethodGet, "/api/v1/policies", http.StatusOK, false},
		{http.MethodPost, "/api/v1/policies/grade", http.StatusOK, false},
		{http.MethodPost, "/api/v1/governance/check", http.StatusOK, false},
		{http.MethodPost, "/api/v1/governance/dry-run", http.StatusOK, false},
		{http.MethodPut, "/api/v1/policies/" + uuid.NewString(), http.StatusBadRequest, false},
		{http.MethodPut, "/api/v1/governance/units/" + uuid.NewString(), http.StatusConflict, false},
		{http.MethodPost, "/api/v1/runs", http.StatusCreated, false},
	} {
		t.Run(fmt.Sprintf("%s %s answering %d", tc.method, tc.path, tc.status), func(t *testing.T) {
			h, _ := inboundHarness(t)
			if rec := h.call("wdn_alice", nil); rec.Code != http.StatusOK {
				t.Fatalf("call = %d %s, want 200", rec.Code, rec.Body.String())
			}
			// The profile now denies UI apps; the cached session has not met it.
			unit := types.GovernanceUnit{ID: uuid.New(), Name: "walled", Limits: types.GovernanceLimits{DenyUIApps: true}}
			h.store.profiles = []types.GovernanceUnit{unit}
			h.run.UnitID = &unit.ID
			h.store.putRun(h.run)
			if rec := h.call("wdn_alice", nil); rec.Code != http.StatusOK {
				t.Fatalf("call on the cached session = %d %s, want 200", rec.Code, rec.Body.String())
			}
			h.srv.dropInboundOnWrite(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(tc.status)
			})).ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(tc.method, tc.path, nil))
			want := http.StatusOK
			if tc.drops {
				want = http.StatusForbidden
			}
			if rec := h.call("wdn_alice", nil); rec.Code != want {
				t.Fatalf("call after the write = %d %s, want %d", rec.Code, rec.Body.String(), want)
			}
		})
	}
}

// TestInboundSessionDropIsMountedOnTheRouter: the real router drops the cache on a policy write that
// succeeds, and keeps it on one that is refused.
func TestInboundSessionDropIsMountedOnTheRouter(t *testing.T) {
	h := newHarness(t)
	srv := testServer(t, baseTestConfig(h, &memPolicyStore{rows: map[uuid.UUID]types.RunPolicy{}}))
	cached := func() int {
		srv.uiInbound.mu.Lock()
		defer srv.uiInbound.mu.Unlock()
		return len(srv.uiInbound.sessions)
	}
	seed := func() {
		srv.uiInbound.remember("k", uiSession{}, time.Now(), srv.uiInbound.drops.Load())
	}
	seed()
	if w := do(t, srv, http.MethodPost, "/api/v1/policies", adminToken, `{`); w.Code != http.StatusBadRequest || cached() != 1 {
		t.Fatalf("refused create = %d with %d cached, want 400 with 1", w.Code, cached())
	}
	if w := do(t, srv, http.MethodPost, "/api/v1/policies", adminToken,
		`{"name":"prod","spec":{"min_confinement_class":"CC2","allowed_domains":["a.example.com"]}}`); w.Code != http.StatusCreated || cached() != 0 {
		t.Fatalf("create = %d with %d cached, want 201 with 0", w.Code, cached())
	}
}

// saveRevivedRestrictions changes the restrictions a run's profile folds in, so it drops the cache too.
func TestInboundSessionDropsOnRevivedRestrictions(t *testing.T) {
	srv := &Server{cfg: Config{Store: &restrictionSetStore{}}}
	srv.uiInbound.remember("k", uiSession{}, time.Now(), srv.uiInbound.drops.Load())
	run := types.AgentRun{ID: uuid.New(), RestrictionIDs: []uuid.UUID{uuid.New()}}
	if err := srv.saveRevivedRestrictions(context.Background(), run, nil); err != nil {
		t.Fatalf("saveRevivedRestrictions = %+v", err)
	}
	srv.uiInbound.mu.Lock()
	defer srv.uiInbound.mu.Unlock()
	if n := len(srv.uiInbound.sessions); n != 0 {
		t.Errorf("%d sessions cached after the restrictions changed, want 0", n)
	}
}

type restrictionSetStore struct{ unsupportedRunStore }

func (*restrictionSetStore) SetRunRestrictionIDs(context.Context, uuid.UUID, []uuid.UUID) error {
	return nil
}

// uiWriteRaceStore runs a test's one-shot hook after a read has been answered, so a write can complete between
// the read a check rests on and that check's publication.
type uiWriteRaceStore struct {
	*uiTokenStore
	afterUnitRead, afterPolicyRead atomic.Pointer[func()]
}

func runOnce(hook *atomic.Pointer[func()]) {
	if f := hook.Swap(nil); f != nil {
		(*f)()
	}
}

func (s *uiWriteRaceStore) GetGovernanceUnitChain(ctx context.Context, id uuid.UUID) ([]types.GovernanceUnit, error) {
	chain, err := s.uiTokenStore.GetGovernanceUnitChain(ctx, id)
	runOnce(&s.afterUnitRead)
	return chain, err
}

func (s *uiWriteRaceStore) QueryAuditEvents(ctx context.Context, runID uuid.UUID, limit int) ([]types.AuditEvent, error) {
	events, err := s.uiTokenStore.QueryAuditEvents(ctx, runID, limit)
	runOnce(&s.afterPolicyRead)
	return events, err
}

// onWriteRaceStore puts a uiWriteRaceStore under h, and counts the relay's dials in dials.
func onWriteRaceStore(h *uiHarness, dials *int32) *uiWriteRaceStore {
	st := &uiWriteRaceStore{uiTokenStore: h.srv.cfg.Store.(*uiTokenStore)}
	h.srv.cfg.Store = st
	countingSocat(h, dials)
	return st
}

// completeGovernanceWrite is one successful write through the router's drop: apply is the commit.
func completeGovernanceWrite(h *uiHarness, path string, apply func()) {
	h.srv.dropInboundOnWrite(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		apply()
		w.WriteHeader(http.StatusOK)
	})).ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodPut, path, nil))
}

// TestUIGateway_InFlightCheckDoesNotOutliveAWrite: a profile write completes after a check has read the old
// profile and before that check records its pass. The racing request may pass, but the pass is not kept: the
// next request, minted in the same second so under the same uiReassertKey, on the warm connection, meets the
// profile. On the old code the pass lands in the emptied uiReassert map and that request is served (200).
func TestUIGateway_InFlightCheckDoesNotOutliveAWrite(t *testing.T) {
	for _, tc := range []struct {
		name string
		// warm: the race is uiReassertRelay's on a pooled connection. Otherwise it is uiDial's on the first
		// request, whose re-assert reads the profile once before uiDial's own read.
		warm bool
	}{
		{"uiReassertRelay", true},
		{"uiDial", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := inboundHarnessOn(t, okBackend())
			var dials int32
			st := onWriteRaceStore(h, &dials)
			unit := types.GovernanceUnit{ID: uuid.New(), Name: "walled"}
			h.store.profiles = []types.GovernanceUnit{unit}
			h.run.UnitID = &unit.ID
			h.store.putRun(h.run)

			write := func() {
				completeGovernanceWrite(h, "/api/v1/governance/units/"+unit.ID.String(), func() {
					unit.Limits.DenyUIApps = true
					h.store.profiles = []types.GovernanceUnit{unit}
				})
			}
			if tc.warm {
				if rec := h.call("wdn_alice", nil); rec.Code != http.StatusOK {
					t.Fatalf("warming call = %d %s, want 200", rec.Code, rec.Body.String())
				}
				h.clock.advance(uiReassertInterval + time.Second) // past the session's window and the debounce
				st.afterUnitRead.Store(&write)
			} else {
				afterReassert := func() { st.afterUnitRead.Store(&write) }
				st.afterUnitRead.Store(&afterReassert)
			}
			if rec := h.call("wdn_alice", nil); rec.Code != http.StatusOK {
				t.Fatalf("racing call = %d %s, want 200 on its pre-write check", rec.Code, rec.Body.String())
			}
			if st.afterUnitRead.Load() != nil {
				t.Fatal("the write never ran: the race did not happen")
			}
			rec := h.call("wdn_alice", nil)
			if rec.Code != http.StatusForbidden || respondedReason(t, rec) != string(authz.ReasonGovernanceUnit) {
				t.Fatalf("call after the write = %d %s, want 403 %s", rec.Code, rec.Body.String(), authz.ReasonGovernanceUnit)
			}
			if got := atomic.LoadInt32(&dials); got != 1 {
				t.Fatalf("%d dials, want 1: the later calls must be on the warm connection", got)
			}
		})
	}
}

// TestUIGateway_InFlightAdmissionDoesNotOutliveAWrite: a policy write taking the caller off the app completes
// after an admission has read the old apps and before its session is cached. The racing request may pass, but
// the session is not kept: the next request is admitted afresh and refused. It is a policy write because that
// is what this cache holds; a profile's denial is the re-assert's, which meets it either way. On the old code
// the session lands in the emptied uiInbound.sessions map and that request is served (200) for 30 seconds.
// This pins the cache against a write in flight; it isn't proof that editing a policy reaches a run already going.
func TestUIGateway_InFlightAdmissionDoesNotOutliveAWrite(t *testing.T) {
	h := inboundHarnessOn(t, okBackend(), "user:bob")
	var dials int32
	st := onWriteRaceStore(h, &dials)
	if rec := h.call("wdn_bob", nil); rec.Code != http.StatusOK {
		t.Fatalf("warming call = %d %s, want 200", rec.Code, rec.Body.String())
	}
	h.clock.advance(inboundResolveTTL + time.Second)
	write := func() {
		completeGovernanceWrite(h, "/api/v1/policies/"+uuid.NewString(), func() {
			h.store.putEffectivePolicy(h.run.ID, types.RunPolicySpec{MinConfinementClass: types.CC2,
				UIApps: []types.UIApp{{Name: "code", Port: uiTestPort, Inbound: true}}})
		})
	}
	st.afterPolicyRead.Store(&write)
	if rec := h.call("wdn_bob", nil); rec.Code != http.StatusOK {
		t.Fatalf("racing call = %d %s, want 200 on its pre-write admission", rec.Code, rec.Body.String())
	}
	if st.afterPolicyRead.Load() != nil {
		t.Fatal("the write never ran: the race did not happen")
	}
	rec := h.call("wdn_bob", nil)
	if rec.Code != http.StatusNotFound || respondedReason(t, rec) != reasonInboundNotFound {
		t.Fatalf("call after the write = %d %s, want 404 %s", rec.Code, rec.Body.String(), reasonInboundNotFound)
	}
	if got := atomic.LoadInt32(&dials); got != 1 {
		t.Fatalf("%d dials, want 1: the later calls must be on the warm connection", got)
	}
}

// TestInboundSessionDropsBeforeTheAnswerLeaves: the cache is empty when a successful write's status goes out, by
// WriteHeader, by a first Write or by a Flush, since a large answer reaches the client before the handler
// returns. On the old code the drop ran only after the handler. A refused write keeps it.
func TestInboundSessionDropsBeforeTheAnswerLeaves(t *testing.T) {
	for _, tc := range []struct {
		name   string
		answer func(http.ResponseWriter)
		want   int
	}{
		{"WriteHeader", func(w http.ResponseWriter) { w.WriteHeader(http.StatusOK) }, 0},
		{"Write", func(w http.ResponseWriter) { _, _ = w.Write([]byte("{}")) }, 0},
		{"Flush", func(w http.ResponseWriter) { w.(http.Flusher).Flush() }, 0},
		{"refused", func(w http.ResponseWriter) { w.WriteHeader(http.StatusConflict) }, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := &Server{}
			srv.uiInbound.remember("k", uiSession{}, time.Now(), 0)
			srv.dropInboundOnWrite(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				tc.answer(w)
				srv.uiInbound.mu.Lock()
				defer srv.uiInbound.mu.Unlock()
				if n := len(srv.uiInbound.sessions); n != tc.want {
					t.Errorf("%d sessions cached once the answer went out, want %d", n, tc.want)
				}
			})).ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodPut, "/api/v1/policies/"+uuid.NewString(), nil))
		})
	}
}

// TestUIGateway_InboundTokenObeysDataOut: an inbound token reaches a web app under the run's recorded data_out
// rule as the browser entry does (refuseAppDataOut): review and blocked refuse it with a run.data_out.deny row
// for the app, allowed admits it, and a caller with no reach still gets the one 404.
func TestUIGateway_InboundTokenObeysDataOut(t *testing.T) {
	withRule := func(t *testing.T, rule types.TransferRule, callers ...string) (*uiHarness, chan http.Header) {
		t.Helper()
		h, seen := inboundHarness(t, callers...)
		h.store.putEffectivePolicy(h.run.ID, types.RunPolicySpec{MinConfinementClass: types.CC2, DataOut: rule,
			UIApps: []types.UIApp{{Name: "code", Port: uiTestPort, Inbound: true, Callers: callers}}})
		return h, seen
	}
	for _, rule := range []types.TransferRule{types.TransferBlocked, types.TransferReview} {
		t.Run(string(rule)+" refuses the owner's token", func(t *testing.T) {
			h, seen := withRule(t, rule)
			rec := h.call("wdn_alice", nil)
			if rec.Code != http.StatusForbidden || respondedReason(t, rec) != reasonDataOutBlocked {
				t.Fatalf("call = %d %s, want 403 %s", rec.Code, rec.Body.String(), reasonDataOutBlocked)
			}
			rows := h.audit.auditRows("run.data_out.deny", "denied")
			if len(rows) != 1 || rows[0].Actor != h.owner || !strings.Contains(string(rows[0].Data), `"path":"app"`) || !strings.Contains(string(rows[0].Data), `"rule":"`+string(rule)+`"`) {
				t.Errorf("run.data_out.deny rows = %+v, want one by %s for the app under %s", rows, h.owner, rule)
			}
			if rows := h.audit.auditRows("inbound.deny", "denied"); len(rows) != 1 || rows[0].Actor != h.owner || !h.audit.hasDataValue("reason", inboundDenyDataOut) {
				t.Errorf("inbound.deny rows = %+v, want one data_out by %s", rows, h.owner)
			}
			if rows := h.audit.auditRows("inbound.allow", "success"); len(rows) != 0 {
				t.Errorf("inbound.allow rows = %+v, want none", rows)
			}
			select {
			case <-seen:
				t.Error("the sandbox app was reached under a held data_out rule")
			default:
			}
		})
	}

	t.Run("a named caller's token is refused too", func(t *testing.T) {
		h, _ := withRule(t, types.TransferBlocked, "user:bob")
		if rec := h.call("wdn_bob", nil); rec.Code != http.StatusForbidden || respondedReason(t, rec) != reasonDataOutBlocked {
			t.Fatalf("call = %d %s, want 403 %s", rec.Code, rec.Body.String(), reasonDataOutBlocked)
		}
		if rows := h.audit.auditRows("run.data_out.deny", "denied"); len(rows) != 1 || rows[0].Actor != "bob" {
			t.Errorf("run.data_out.deny rows = %+v, want one by bob", rows)
		}
	})

	t.Run("allowed admits", func(t *testing.T) {
		h, _ := withRule(t, types.TransferAllowed)
		if rec := h.call("wdn_alice", nil); rec.Code != http.StatusOK || rec.Body.String() != "sandbox app" {
			t.Fatalf("call = %d %s, want 200", rec.Code, rec.Body.String())
		}
		if rows := h.audit.auditRows("run.data_out.deny", "denied"); len(rows) != 0 {
			t.Errorf("run.data_out.deny rows = %+v, want none", rows)
		}
	})

	t.Run("a caller with no reach still gets the one 404", func(t *testing.T) {
		h, _ := withRule(t, types.TransferBlocked, "user:bob")
		rec := h.call("wdn_carol", nil)
		if rec.Code != http.StatusNotFound || respondedReason(t, rec) != reasonInboundNotFound {
			t.Fatalf("call = %d %s, want 404 %s", rec.Code, rec.Body.String(), reasonInboundNotFound)
		}
		if rows := h.audit.auditRows("run.data_out.deny", "denied"); len(rows) != 0 {
			t.Errorf("run.data_out.deny rows = %+v, want none: the rule is no oracle to a caller with no reach", rows)
		}
	})
}

// TestInboundTake_PastTheCapASpentCallerIsStillLimited: when a bucket map passes maxInboundEntries, the buckets
// that have refilled go and a caller who has spent theirs keeps an empty one, so the cap never resets a limit.
func TestInboundTake_PastTheCapASpentCallerIsStillLimited(t *testing.T) {
	var st uiInboundState
	start := time.Now()
	for i := range maxInboundEntries {
		st.take(uuid.New(), fmt.Sprintf("idle-%d", i), start, "")
	}
	now := start.Add(time.Minute)
	for range int(inboundCallerBurst) {
		if refused, _ := st.take(uuid.New(), "bob", now, ""); refused != "" {
			t.Fatalf("bob was refused by %q within his burst", refused)
		}
	}
	// The maps are over the cap now, so the next new keys prune them.
	if refused, _ := st.take(uuid.New(), "carol", now, ""); refused != "" {
		t.Fatalf("carol, a new caller, was refused by %q", refused)
	}
	if got := len(st.callers); got > 4 {
		t.Errorf("callers holds %d buckets after the prune, want only the live ones", got)
	}
	if refused, _ := st.take(uuid.New(), "bob", now, ""); refused != "caller" {
		t.Errorf("bob, with his bucket spent, was refused by %q after the cap, want \"caller\"", refused)
	}
}

// TestInboundTake_PastTheCapWithEveryBucketSpentDropsOnlyTheOneClosestToRefilled: if no bucket has refilled, one
// pass drops the one with the most tokens once refilled, and no other. Here that is not the one idle longest: A,
// idle a second, is at 50 of 100; B, idle 100ms from 90, is at 95.
func TestInboundTake_PastTheCapWithEveryBucketSpentDropsOnlyTheOneClosestToRefilled(t *testing.T) {
	now := time.Now()
	m := map[string]*inboundBucket{}
	for i := range maxInboundEntries {
		m[fmt.Sprintf("spent-%d", i)] = &inboundBucket{tokens: 0, last: now}
	}
	m["A"] = &inboundBucket{tokens: 0, last: now.Add(-time.Second)}
	m["B"] = &inboundBucket{tokens: 90, last: now.Add(-100 * time.Millisecond)}
	pruneBuckets(m, now, 50, 100)
	if len(m) != maxInboundEntries+1 {
		t.Fatalf("map holds %d buckets, want %d: one dropped", len(m), maxInboundEntries+1)
	}
	if _, ok := m["B"]; ok {
		t.Error("B, closest to refilled, survived")
	}
	if _, ok := m["A"]; !ok {
		t.Error("A, idle longest but further from refilled, was dropped")
	}
}
