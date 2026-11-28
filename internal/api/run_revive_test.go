// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/armscope"
	"github.com/cjohnstoniv/wardyn/internal/auth/oidc"
	"github.com/cjohnstoniv/wardyn/internal/egress"
	"github.com/cjohnstoniv/wardyn/internal/egress/proxy"
	"github.com/cjohnstoniv/wardyn/internal/hoptls"
	"github.com/cjohnstoniv/wardyn/internal/identity"
	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/runnerwire"
	"github.com/cjohnstoniv/wardyn/internal/secretstore/kek"
	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// reviveStore is lostStore plus store.RunReviver and the profile list, with
// MarkRunRevived's PG condition.
type reviveStore struct {
	*lostStore
	profiles []types.GovernanceUnit
	release  string
	// cfg is the run's stored proxy config in the clear; the store.RunProxyConfigs
	// methods below seal and open it under key as a PG row would hold it
	// (run_proxy_config.go). A revive's write replaces it.
	cfg     []byte
	key     []byte
	dropped bool
	// capFull is store.PG's deployment cap already full: the claim of a revive
	// that starts an agent, which would take a slot, answers ErrRunCapReached.
	capFull bool
	// selfCounted is the run itself still reading as holding a slot (a kept
	// outage run whose agent stopped can); CountNonTerminalRuns counts it
	// unless except names it.
	selfCounted bool
	// countErr makes CountNonTerminalRuns fail, as an unreadable store would.
	countErr error
}

var _ store.RunProxyConfigs = (*reviveStore)(nil)

func (s *reviveStore) ListGovernanceMemberships(context.Context) ([]types.GovernanceMembership, error) {
	return allRowsFor(s.profiles), nil
}

// ListMembershipsFor is the same table as the owner's own session reads it: each unit's `all` row matches
// every caller.
func (s *reviveStore) ListMembershipsFor(context.Context, []string, []string, string) ([]store.MembershipMatch, error) {
	out := make([]store.MembershipMatch, 0, len(s.profiles))
	for i, m := range allRowsFor(s.profiles) {
		out = append(out, store.MembershipMatch{Membership: m, Unit: s.profiles[i]})
	}
	return out, nil
}

// GetWorkspace serves the workspaces the run records, unpinned, as the owner re-check reads them (runStrictPins).
func (s *reviveStore) GetWorkspace(_ context.Context, id uuid.UUID) (types.Workspace, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if slices.Contains(s.run.WorkspaceIDs, id) || (s.run.WorkspaceID != nil && *s.run.WorkspaceID == id) {
		return types.Workspace{ID: id, Name: "owner-ws"}, nil
	}
	return types.Workspace{}, store.ErrNotFound
}

func (s *reviveStore) PutRunProxyConfig(_ context.Context, id uuid.UUID, sealed []byte) error {
	plain, err := kek.Open(s.key, sealed, runProxyConfigAAD(id))
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.cfg, s.dropped = plain, false
	return nil
}

func (s *reviveStore) GetRunProxyConfig(_ context.Context, id uuid.UUID) ([]byte, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.cfg == nil || s.dropped || id != s.run.ID {
		return nil, store.ErrNotFound
	}
	return kek.Seal(s.key, s.cfg, runProxyConfigAAD(id))
}

func (s *reviveStore) DeleteRunProxyConfig(context.Context, uuid.UUID) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.dropped = true
	return nil
}

func (s *reviveStore) PurgeTerminalRunProxyConfigs(context.Context) (int64, error) { return 0, nil }

func (s *reviveStore) MarkRunRevived(_ context.Context, _ uuid.UUID, from types.LostReason, ended *store.EndedKept, limit int, startsAgent bool) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if limit > 0 && s.capFull && startsAgent {
		return false, store.ErrRunCapReached
	}
	if s.state != types.RunRunning || (s.run.LostAt != nil) != (from != "") || s.run.LostReason != from {
		return false, nil
	}
	switch from {
	case "", types.LostOutage, types.LostReboot:
	case types.LostEnded:
		if ended == nil || !s.run.LostAt.Equal(ended.LostAt) || !s.run.LostAt.After(ended.KeptAfter) ||
			(s.run.EndsAt != nil && !s.run.EndsAt.After(ended.Now)) {
			return false, nil
		}
	default:
		return false, nil
	}
	s.run.LostAt, s.run.LostReason = nil, ""
	s.lapsed = false
	return true, nil
}

func (s *reviveStore) SetRunProxyRelease(_ context.Context, _ uuid.UUID, release string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.release = release
	return nil
}

func (s *reviveStore) ListRunProxyReleases(context.Context) ([]store.RunProxyRelease, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return []store.RunProxyRelease{{RunID: s.run.ID, CreatedBy: s.run.CreatedBy, State: s.state, Release: s.release}}, nil
}

func (s *reviveStore) GetRun(ctx context.Context, id uuid.UUID) (types.AgentRun, error) {
	if id != s.run.ID {
		return types.AgentRun{}, store.ErrNotFound
	}
	return s.lostStore.GetRun(ctx, id)
}

func (s *reviveStore) ListGovernanceUnits(context.Context) ([]types.GovernanceUnit, error) {
	return s.profiles, nil
}

// CountNonTerminalRuns: the deployment's one other run fills the cap when capFull;
// the run itself counts when selfCounted, unless except names it.
func (s *reviveStore) CountNonTerminalRuns(_ context.Context, except uuid.UUID) (int, error) {
	if s.countErr != nil {
		return 0, s.countErr
	}
	n := 0
	if s.capFull {
		n++
	}
	if s.selfCounted && except != s.run.ID {
		n++
	}
	return n, nil
}

// reviveRunner is lostRunner that can replace a proxy; replaced is every
// config it was handed.
type reviveRunner struct {
	*lostRunner
	replaced   [][]byte
	replaceErr error
	// status overrides the container's OWN reported status (Status, not
	// AgentStatus): "" keeps fakeRunner's RUNNING default. F1.2: an outage run
	// whose end passed has its agent stopped too (run_lost.go), which revive
	// detects by probing this, never by trusting lost_reason alone.
	status types.RunState
	// statusErr makes Status fail, as a wedged daemon would: the probe could
	// not observe the agent at all.
	statusErr error
	onEnsure  func()
	// onReplace runs inside ReplaceProxy with the new proxy's config, as that proxy's startup renewal does.
	onReplace func(cfg []byte)
}

func (r *reviveRunner) CanReplaceProxy(context.Context, string) error { return nil }

// EnsureProxyImage runs onEnsure, when set: what lands while a revive
// prepares its image, between its admission and its claim.
func (r *reviveRunner) EnsureProxyImage(context.Context) error {
	if r.onEnsure != nil {
		r.onEnsure()
	}
	return nil
}

func (r *reviveRunner) Status(context.Context, string) (runner.Status, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.statusErr != nil {
		return runner.Status{}, r.statusErr
	}
	if r.status == "" {
		return runner.Status{State: types.RunRunning}, nil
	}
	return runner.Status{State: r.status}, nil
}

func (r *reviveRunner) ReplaceProxy(_ context.Context, _ string, cfg []byte) error {
	if r.onReplace != nil && r.replaceErr == nil {
		r.onReplace(cfg)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.replaceErr != nil {
		return r.replaceErr
	}
	r.replaced = append(r.replaced, cfg)
	return nil
}

type reviveFixture struct {
	*lostFixture
	rs      *reviveStore
	rr      *reviveRunner
	profile types.GovernanceUnit
	// currentCAPEM is the internal (hoptls) CA the fixture's control plane
	// hands out NOW, distinct from the CA baked into the run's rendered
	// (pre-revive) proxy config — a revive must replace it, never keep it.
	currentCAPEM string
}

// newReviveFixture is a run lost to an outage: its owner's profile, as
// captured at create, now denies api.openai.com and pat.example, and its
// proxy config (stopped, kept) carries an injection and a brokered PAT for
// those hosts, plus the per-run MITM CA and a control-plane URL+CA (hoptls)
// pair distinct from the deployment's current one.
func newReviveFixture(t *testing.T) *reviveFixture {
	t.Helper()
	f := &reviveFixture{lostFixture: newLostFixture(t)}
	f.profile = types.GovernanceUnit{ID: uuid.New(), Name: "contractors",
		Ceiling: types.RunPolicySpec{DeniedDomains: []string{"api.openai.com", "pat.example"}}}
	f.st.run.UnitID = &f.profile.ID
	f.st.run.SandboxRef = "wardyn-agent-" + f.st.run.ID.String()
	f.run = f.st.run
	f.rs = &reviveStore{lostStore: f.ls, profiles: []types.GovernanceUnit{f.profile}}
	oldCA := testHopCA(t)
	currentCA := testHopCA(t)
	cfg, err := runner.BuildProxyConfig(f.run.ID, runner.ProxyConfig{
		RunToken:          "old-token",
		ControlPlaneURL:   "http://127.0.0.1:8081",
		ControlPlaneCAPEM: string(oldCA.CertPEM),
		// Every injection's host is listed exactly, as the proxy that ran needed to start with it.
		Policy: types.RunPolicySpec{AllowedDomains: []string{"api.openai.com", "api.anthropic.com", "artifactory.corp.example"}},
		Injection: []runner.InjectionGrant{
			{GrantID: uuid.New(), Rule: egress.InjectionRule{Host: "api.openai.com", Header: "Authorization", Format: "Bearer %s"}},
			{GrantID: uuid.New(), Rule: egress.InjectionRule{Host: "artifactory.corp.example", Header: "x-api-key", Format: "%s"}},
		},
		PATGrants:     map[string]proxy.PATGrant{"pat.example": {GrantID: uuid.New()}, "git.example": {GrantID: uuid.New()}},
		MITMCACertPEM: "ca-cert",
		MITMCAKeyPEM:  "ca-key",
	}, runner.ProxyListenPort)
	if err != nil {
		t.Fatal(err)
	}
	f.rr = &reviveRunner{lostRunner: f.lr}
	key := make([]byte, kek.DEKSize)
	f.rs.cfg, f.rs.key, f.srv.cfg.RunConfigKey = cfg, key, key
	f.srv.cfg.Store = f.rs
	f.srv.cfg.Runner = f.rr
	f.srv.cfg.ControlPlaneURL = "https://wardynd:8443"
	f.srv.cfg.ControlPlaneCAPEM = string(currentCA.CertPEM)
	f.currentCAPEM = string(currentCA.CertPEM)
	f.ls.lapsed = true
	f.sweepTokens(t)
	if lostAt, reason := f.st.lost(); lostAt == nil || reason != types.LostOutage {
		t.Fatalf("fixture: lost = %v %q, want lost (outage)", lostAt, reason)
	}
	f.run = f.st.run
	return f
}

// testHopCA mints a fresh internal (hoptls) CA for a test, as
// internal/api/proxy_hop_tls_test.go's TestDispatch_ProxyConfigCarriesControlPlaneCA does.
func testHopCA(t *testing.T) *hoptls.CA {
	t.Helper()
	blob, err := hoptls.NewCA(time.Now())
	if err != nil {
		t.Fatal(err)
	}
	ca, err := hoptls.ParseCA(blob)
	if err != nil {
		t.Fatal(err)
	}
	return ca
}

// revive POSTs /runs/{id}/revive as the admin token: a caller whose OWN
// ceiling is empty, which is the point.
func (f *reviveFixture) revive(t *testing.T) int {
	t.Helper()
	return do(t, f.srv, http.MethodPost, "/api/v1/runs/"+f.run.ID.String()+"/revive", adminToken, "").Code
}

func (f *reviveFixture) newConfig(t *testing.T) *proxy.Config {
	t.Helper()
	if len(f.rr.replaced) != 1 {
		t.Fatalf("ReplaceProxy calls = %d, want 1", len(f.rr.replaced))
	}
	cfg, err := proxy.LoadConfigBytes(f.rr.replaced[0])
	if err != nil {
		t.Fatalf("the revived proxy's config does not load: %v", err)
	}
	return cfg
}

// TestReviveRun_TheOwnersCeilingNotTheCallers is RL-10's security core. An
// admin revives a member's run lost to an outage. The new proxy gets a fresh
// token and the member's CURRENT profile denies over the frozen policy, with
// the credential lanes to those hosts dropped — never the admin's empty
// ceiling. Nothing else changes: the MITM CA and the allowlist carry over.
func TestReviveRun_TheOwnersCeilingNotTheCallers(t *testing.T) {
	f := newReviveFixture(t)
	if code := f.revive(t); code != http.StatusOK {
		t.Fatalf("revive: code %d, want 200", code)
	}
	cfg := f.newConfig(t)

	for _, host := range f.profile.Ceiling.DeniedDomains {
		if !slices.Contains(cfg.Policy.DeniedDomains, host) {
			t.Errorf("denied_domains = %v; want the owner's profile deny %q re-asserted", cfg.Policy.DeniedDomains, host)
		}
	}
	for _, in := range cfg.Injection {
		if in.Host == "api.openai.com" {
			t.Error("the injection to a host the owner's profile denies survived the revive")
		}
	}
	if _, ok := cfg.PATGrants["pat.example"]; ok {
		t.Error("the brokered PAT for a host the owner's profile denies survived the revive")
	}
	if _, ok := cfg.PATGrants["git.example"]; !ok || len(cfg.Injection) != 1 {
		t.Errorf("PAT grants %v, injections %v; want the lanes to allowed hosts kept", cfg.PATGrants, cfg.Injection)
	}
	if cfg.RunToken == "old-token" || cfg.RunToken == "" || cfg.ControlPlaneURL != "https://wardynd:8443" {
		t.Errorf("run token %q, control plane %q; want a fresh token and the current control plane", cfg.RunToken, cfg.ControlPlaneURL)
	}
	// The URL and its CA are rewritten TOGETHER: a revive must never keep the
	// old rendered config's CA under the current URL, which would leave the
	// proxy trusting a certificate that does not attest to where it now dials.
	if cfg.ControlPlaneCAPEM != f.currentCAPEM || cfg.ControlPlaneCAPEM == "" {
		t.Errorf("control plane CA = %q; want the deployment's CURRENT internal CA, not the rendered config's old one", cfg.ControlPlaneCAPEM)
	}
	claims, err := f.srv.cfg.Identity.Verify(context.Background(), cfg.RunToken, internalAudience)
	if err != nil || claims.RunID != f.run.ID || claims.Sub != f.run.CreatedBy {
		t.Errorf("fresh token claims %+v (err %v); want this run, minted for its owner %q", claims, err, f.run.CreatedBy)
	}
	if cfg.MITMCAKeyPEM != "ca-key" || cfg.MITMCACertPEM != "ca-cert" || !slices.Equal(cfg.Policy.AllowedDomains, []string{"api.openai.com", "api.anthropic.com", "artifactory.corp.example"}) {
		t.Error("the revive changed the MITM CA or the allowlist; it may only add denies and a token")
	}

	if lostAt, _ := f.st.lost(); lostAt != nil || f.rs.release == "" {
		t.Errorf("lost_at %v, proxy release %q; want the run live on this release", lostAt, f.rs.release)
	}
	ev := f.audit.eventsFor(f.run.ID, "run.revive")
	if len(ev) != 1 || ev[0].Outcome != "success" {
		t.Fatalf("run.revive events = %+v, want one success", ev)
	}
	data := leaseAuditData(t, ev[0])
	if data["subject"] != f.run.CreatedBy || ev[0].Actor == f.run.CreatedBy || data["denies_added"] != float64(2) || data["from"] != "outage" {
		t.Errorf("run.revive actor %q data %v; want the admin as actor, the owner as subject, 2 denies added, from outage", ev[0].Actor, data)
	}
}

// TestReviveRun_NothingNewDeniedAnswersAnEmptyList pins denied_added on the
// wire: a revive whose ceiling adds no host must say [], not null, which the
// console reads with .length.
func TestReviveRun_NothingNewDeniedAnswersAnEmptyList(t *testing.T) {
	f := newReviveFixture(t)
	f.rs.profiles[0].Ceiling.DeniedDomains = nil
	w := do(t, f.srv, http.MethodPost, "/api/v1/runs/"+f.run.ID.String()+"/revive", adminToken, "")
	if w.Code != http.StatusOK {
		t.Fatalf("revive: code %d (%s), want 200", w.Code, w.Body.String())
	}
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(w.Body.Bytes(), &raw); err != nil {
		t.Fatal(err)
	}
	if got := string(raw["denied_added"]); got != "[]" {
		t.Errorf("denied_added = %s, want []", got)
	}
}

// TestReviveRun_NotRunningReasonIsPinned covers a run outside RunRunning,
// which cannot be revived at all — reviveEligible's very first check.
// Asserts the LITERAL wire value, not the Go const, so a rename of
// reasonReviveNotRunning without updating docs/sdk.md fails here too.
func TestReviveRun_NotRunningReasonIsPinned(t *testing.T) {
	f := newReviveFixture(t)
	f.st.state = types.RunCompleted
	w := do(t, f.srv, http.MethodPost, "/api/v1/runs/"+f.run.ID.String()+"/revive", adminToken, "")
	if w.Code != http.StatusConflict {
		t.Fatalf("status = %d, want 409 (body %s)", w.Code, w.Body.String())
	}
	if got := errorReason(w); got != "revive_not_running" {
		t.Errorf("reason = %q, want the literal %q", got, "revive_not_running")
	}
}

// A run a suspension killed cannot be brought back by a revive, whoever asks after a reactivation: a
// revive only replaces the proxy of a run still RUNNING, so a run it reaches was live, and made, before.
func TestReviveRun_RefusesAKilledRun(t *testing.T) {
	f := newReviveFixture(t)
	f.st.state = types.RunKilled
	w := do(t, f.srv, http.MethodPost, "/api/v1/runs/"+f.run.ID.String()+"/revive", adminToken, "")
	if w.Code != http.StatusConflict || errorReason(w) != "revive_not_running" {
		t.Fatalf("revive of a killed run = %d %q, want 409 revive_not_running (body %s)", w.Code, errorReason(w), w.Body.String())
	}
}

// TestReviveRun_Refusals: every refusal leaves the run lost with no proxy.
func TestReviveRun_Refusals(t *testing.T) {
	cases := map[string]struct {
		arrange func(f *reviveFixture)
		code    int
	}{
		"the captured profile is gone": {func(f *reviveFixture) { f.rs.profiles = nil }, http.StatusConflict},
		"the git broker would lose GitHub": {func(f *reviveFixture) {
			f.rs.profiles[0].Ceiling.DeniedDomains = append(f.rs.profiles[0].Ceiling.DeniedDomains, "github.com")
			var cfg map[string]any
			_ = json.Unmarshal(f.rs.cfg, &cfg)
			cfg["git_grants"] = map[string]string{"acme/app": uuid.NewString()}
			f.rs.cfg, _ = json.Marshal(cfg)
		}, http.StatusConflict},
		"a reboot stopped its agent and the runner cannot start it": {func(f *reviveFixture) { f.st.run.LostReason = types.LostReboot }, http.StatusConflict},
		"it ended and was not extended": {func(f *reviveFixture) {
			end := f.now.Add(-time.Minute)
			f.st.run.LostReason, f.st.run.EndsAt = types.LostEnded, &end
		}, http.StatusConflict},
		"it passed its end": {func(f *reviveFixture) {
			end := f.now.Add(-time.Minute)
			f.st.run.EndsAt = &end
		}, http.StatusConflict},
		"a config for another run": {func(f *reviveFixture) {
			f.rs.cfg, _ = runner.BuildProxyConfig(uuid.New(), runner.ProxyConfig{RunToken: "x", ControlPlaneURL: "http://x"}, 3128)
		}, http.StatusConflict},
	}
	denied := map[string]string{"the git broker would lose GitHub": "revive_ceiling_denies_git_broker"}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			f := newReviveFixture(t)
			tc.arrange(f)
			w := do(t, f.srv, http.MethodPost, "/api/v1/runs/"+f.run.ID.String()+"/revive", adminToken, "")
			if w.Code != tc.code {
				t.Fatalf("revive: code %d, want %d", w.Code, tc.code)
			}
			if len(f.rr.replaced) != 0 {
				t.Error("a refused revive replaced the proxy")
			}
			if lostAt, _ := f.st.lost(); lostAt == nil {
				t.Error("a refused revive cleared the lost mark")
			}
			// Only the ceiling refusals write a `denied` run.revive row, naming the reason.
			if want := denied[name]; want != "" {
				if got := errorReason(w); got != want {
					t.Errorf("reason = %q, want %q", got, want)
				}
				if ev := f.audit.eventsFor(f.run.ID, "run.revive"); len(ev) != 1 || ev[0].Outcome != "denied" || leaseAuditData(t, ev[0])["reason"] != want {
					t.Errorf("run.revive rows = %+v, want one denied row naming %q", ev, want)
				}
			}
		})
	}
}

// TestReviveRun_AFailedReplaceLosesTheRunAgain: once claimed, a lost run whose
// proxy cannot be replaced, whatever the error, must not look live. It is
// marked lost (outage) again with its proxy stopped, and the failure is
// audited. A live run is lost again only when its old proxy may be gone.
func TestReviveRun_AFailedReplaceLosesTheRunAgain(t *testing.T) {
	for name, tc := range map[string]struct {
		live     bool
		err      error
		lostKept bool
	}{
		"lost, the old proxy removed":   {false, errors.Join(runner.ErrProxyReplaceFailed, errors.New("docker: start proxy: boom")), true},
		"lost, the old proxy untouched": {false, errors.New("docker: pull wardyn-proxy: denied"), true},
		"live, the old proxy removed":   {true, errors.Join(runner.ErrProxyReplaceFailed, errors.New("docker: start proxy: boom")), true},
		"live, the old proxy untouched": {true, errors.New("docker: inspect agent for its proxy address: boom"), false},
	} {
		t.Run(name, func(t *testing.T) {
			f := newReviveFixture(t)
			if tc.live {
				f.st.run.LostAt, f.st.run.LostReason = nil, ""
			}
			f.rs.release = "0.7.12"
			stops := f.lr.proxyStopCount()
			f.rr.replaceErr = tc.err
			if code := f.revive(t); code != http.StatusBadGateway {
				t.Fatalf("revive: code %d, want 502", code)
			}
			lostAt, reason := f.st.lost()
			ev := f.audit.eventsFor(f.run.ID, "run.revive")
			if len(ev) != 1 || ev[0].Outcome != "failure" {
				t.Fatalf("run.revive events = %+v, want one failure", ev)
			}
			lostAgain := leaseAuditData(t, ev[0])["lost_again"] == true
			if f.st.State() != types.RunRunning || f.rs.release != "0.7.12" {
				t.Errorf("state %s, proxy release %q; want RUNNING and the old proxy's release kept", f.st.State(), f.rs.release)
			}
			if !tc.lostKept {
				if lostAt != nil || f.lr.proxyStopCount() != stops || lostAgain {
					t.Errorf("lost = %v, StopProxy +%d, lost_again %v; want the live run and its proxy left alone",
						lostAt, f.lr.proxyStopCount()-stops, lostAgain)
				}
				return
			}
			if lostAt == nil || reason != types.LostOutage || !lostAgain {
				t.Errorf("lost = %v %q, lost_again %v; want the run lost (outage) again", lostAt, reason, lostAgain)
			}
			if f.lr.proxyStopCount() != stops+1 {
				t.Errorf("StopProxy = %d, want one more: the run must have no proxy", f.lr.proxyStopCount()-stops)
			}
		})
	}
}

// TestReviveRun_TheClaimIsOnTheRowAsRead: a run read live that a sweep lost
// before the claim is refused, never revived as if its old proxy still ran.
func TestReviveRun_TheClaimIsOnTheRowAsRead(t *testing.T) {
	f := newReviveFixture(t)
	live := f.run
	live.LostAt, live.LostReason = nil, ""
	_, rerr := f.srv.reviveRunProxy(context.Background(), live, types.ActorHuman, "admin", true)
	if rerr == nil || rerr.status != http.StatusConflict || len(f.rr.replaced) != 0 {
		t.Fatalf("revive of a stale live row = %+v, %d replaces; want 409 and no replace", rerr, len(f.rr.replaced))
	}
	if lostAt, _ := f.st.lost(); lostAt == nil {
		t.Error("the refused claim cleared the lost mark")
	}
}

// TestReviveRun_AStaleLeasePassLeavesTheNewProxy: a lease pass must not stop
// a run's proxy, or revoke its broker, while a revive is in flight or from a
// row it listed before a revive landed.
func TestReviveRun_AStaleLeasePassLeavesTheNewProxy(t *testing.T) {
	f := newReviveFixture(t)
	stale := f.run
	stops, revokes := f.lr.proxyStopCount(), f.brk.count(stale.ID)
	f.srv.reviving.Store(stale.ID, struct{}{})
	f.srv.leaseRun(context.Background(), f.rs, stale)
	f.srv.reviving.Delete(stale.ID)
	if code := f.revive(t); code != http.StatusOK {
		t.Fatalf("revive: code %d, want 200", code)
	}
	f.srv.leaseRun(context.Background(), f.rs, stale)
	if f.lr.proxyStopCount() != stops || f.brk.count(stale.ID) != revokes {
		t.Errorf("StopProxy +%d, broker revokes +%d; want the revived run's proxy and broker left alone",
			f.lr.proxyStopCount()-stops, f.brk.count(stale.ID)-revokes)
	}
}

// TestReviveRun_RestartsALiveRun: the same path gives a live run a new proxy
// under its owner's current denies (the admin "Restart with current limits").
func TestReviveRun_RestartsALiveRun(t *testing.T) {
	f := newReviveFixture(t)
	f.st.run.LostAt, f.st.run.LostReason = nil, ""
	body := `{"run_ids":["` + f.run.ID.String() + `","` + uuid.NewString() + `"]}`
	w := do(t, f.srv, http.MethodPost, "/api/v1/admin/runs/restart", adminToken, body)
	if w.Code != http.StatusOK {
		t.Fatalf("restart: code %d (%s), want 200", w.Code, w.Body.String())
	}
	var out struct {
		Results []adminRestartResult `json:"results"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	if len(out.Results) != 2 || !out.Results[0].OK || out.Results[1].OK || out.Results[1].Error == "" {
		t.Fatalf("results = %+v; want the run restarted and the unknown id reported", out.Results)
	}
	if cfg := f.newConfig(t); !slices.Contains(cfg.Policy.DeniedDomains, "api.openai.com") {
		t.Errorf("denied_domains = %v; want the owner's current deny", cfg.Policy.DeniedDomains)
	}
	if ev := f.audit.eventsFor(f.run.ID, "run.revive"); len(ev) != 1 || leaseAuditData(t, ev[0])["from"] != "live" {
		t.Errorf("run.revive events = %+v, want one from live", ev)
	}
}

// TestReviveRun_ALiveRunIsBounded is #1005 item 2: each revive of a live run
// removes and recreates its proxy, so a second one inside reviveLiveEvery is
// refused 429 revive_live_too_soon on both doors, while a lost run's revive is
// never bounded.
func TestReviveRun_ALiveRunIsBounded(t *testing.T) {
	f := newReviveFixture(t)
	f.st.run.LostAt, f.st.run.LostReason = nil, ""
	if res := f.restart(t); !res.OK {
		t.Fatalf("first restart of a live run: %+v, want OK", res)
	}
	if res := f.restart(t); res.OK || res.Reason != reasonReviveLiveTooSoon {
		t.Fatalf("second restart inside the bound: %+v, want reason %s", res, reasonReviveLiveTooSoon)
	}
	w := do(t, f.srv, http.MethodPost, "/api/v1/runs/"+f.run.ID.String()+"/revive", adminToken, "")
	if w.Code != http.StatusTooManyRequests || errorReason(w) != reasonReviveLiveTooSoon {
		t.Fatalf("revive inside the bound: %d %s, want 429 %s", w.Code, w.Body.String(), reasonReviveLiveTooSoon)
	}
	if n := len(f.rr.replaced); n != 1 {
		t.Fatalf("ReplaceProxy calls = %d, want 1: a refused revive must not touch the proxy", n)
	}

	lostAt := f.now
	f.st.run.LostAt, f.st.run.LostReason = &lostAt, types.LostOutage
	if code := f.revive(t); code != http.StatusOK {
		t.Fatalf("revive of a lost run inside the bound: %d, want 200 — recovery is never bounded", code)
	}

	f.now = f.now.Add(reviveLiveEvery)
	if res := f.restart(t); !res.OK {
		t.Fatalf("restart once the bound lapsed: %+v, want OK", res)
	}
}

// TestReviveRun_AnUntouchedProxyDoesNotArmTheLiveBound: a live-run revive
// whose replace failed before the old proxy was touched (revive_proxy_kept_current)
// replaced nothing, so the next one is not refused as too soon.
func TestReviveRun_AnUntouchedProxyDoesNotArmTheLiveBound(t *testing.T) {
	f := newReviveFixture(t)
	f.st.run.LostAt, f.st.run.LostReason = nil, ""
	f.rr.replaceErr = errors.New("inspect the proxy: daemon busy")
	if res := f.restart(t); res.OK || res.Reason != reasonReviveProxyKeptCurrent {
		t.Fatalf("restart with an untouched failed replace: %+v, want reason %s", res, reasonReviveProxyKeptCurrent)
	}
	f.rr.replaceErr = nil
	if res := f.restart(t); !res.OK {
		t.Fatalf("restart after an untouched failure: %+v, want OK — nothing was replaced to bound", res)
	}
}

// TestAdminProxyWindow lists the runs whose proxy release is outside N and
// N-1, including one no release was recorded for.
func TestAdminProxyWindow(t *testing.T) {
	for _, tc := range []struct {
		current, release string
		in               bool
	}{
		{"0.8.0", "0.8.3", true}, {"0.8.0", "0.7.12", true}, {"0.8.0", "0.6.6", false},
		{"0.8.0", "0.9.0", false}, {"1.0.0", "0.9.0", false}, {"0.8.0", "", false},
	} {
		if got := inProxyWindow(tc.current, tc.release); got != tc.in {
			t.Errorf("inProxyWindow(%q, %q) = %v, want %v", tc.current, tc.release, got, tc.in)
		}
	}

	f := newReviveFixture(t)
	w := do(t, f.srv, http.MethodGet, "/api/v1/admin/runs/proxy-window", adminToken, "")
	var out struct {
		Outside []store.RunProxyRelease `json:"outside"`
	}
	if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &out) != nil || len(out.Outside) != 1 || out.Outside[0].RunID != f.run.ID {
		t.Fatalf("proxy-window: code %d body %s; want the run with no recorded release listed", w.Code, w.Body.String())
	}
	if f.revive(t) != http.StatusOK {
		t.Fatal("revive failed")
	}
	w = do(t, f.srv, http.MethodGet, "/api/v1/admin/runs/proxy-window", adminToken, "")
	if json.Unmarshal(w.Body.Bytes(), &out) != nil || len(out.Outside) != 0 {
		t.Errorf("proxy-window after a revive: %s; want nothing outside the window", w.Body.String())
	}
}

// TestReviveRun_RevokesTheRetiringToken is O2 (least-privilege credentials,
// owner law 2026-09-24): a revive mints a fresh run token, and the OLD one's
// own jti must stop verifying at once rather than waiting out its TTL — a
// live retiring token must not go on answering /internal/* calls once a
// fresh one exists.
func TestReviveRun_RevokesTheRetiringToken(t *testing.T) {
	f := newReviveFixture(t)
	ctx := context.Background()
	old, err := f.srv.cfg.Identity.MintRunIdentity(ctx, f.run.ID, f.run.CreatedBy, f.run.CreatedBy, internalAudience, false)
	if err != nil {
		t.Fatalf("mint the retiring token: %v", err)
	}
	// Splice the real, live old token into the run's rendered (stopped) proxy
	// config, as ProxyConfig would read one back for a genuine revive.
	cfg, err := proxy.LoadConfigBytes(f.rs.cfg)
	if err != nil {
		t.Fatal(err)
	}
	cfg.RunToken = old.Token
	if f.rs.cfg, err = json.Marshal(cfg); err != nil {
		t.Fatal(err)
	}

	if code := f.revive(t); code != http.StatusOK {
		t.Fatalf("revive: code %d, want 200", code)
	}
	if _, verr := f.srv.cfg.Identity.Verify(ctx, old.Token, internalAudience); verr == nil {
		t.Error("the retiring token still verifies after the revive; want it revoked")
	}
	newCfg := f.newConfig(t)
	if _, verr := f.srv.cfg.Identity.Verify(ctx, newCfg.RunToken, internalAudience); verr != nil {
		t.Errorf("the fresh token does not verify: %v", verr)
	}
}

// TestReviveRun_AFailedUntouchedRestartKeepsTheOldTokenLive pins this: a LIVE run's restart whose ReplaceProxy fails
// before the old proxy is touched (a plain inspect error, not
// ErrProxyReplaceFailed) keeps that proxy running — it renews its own token
// and stays that way. The retiring token must therefore still verify
// afterwards: revoking it before ReplaceProxy is even attempted would strand
// a proxy nobody replaced on a token that can neither renew nor decide,
// while its allowlisted egress keeps flowing audit-dark until the
// lapsed-token sweep's ~1h05m window catches it.
func TestReviveRun_AFailedUntouchedRestartKeepsTheOldTokenLive(t *testing.T) {
	f := newReviveFixture(t)
	f.st.run.LostAt, f.st.run.LostReason = nil, "" // live
	ctx := context.Background()
	old, err := f.srv.cfg.Identity.MintRunIdentity(ctx, f.run.ID, f.run.CreatedBy, f.run.CreatedBy, internalAudience, false)
	if err != nil {
		t.Fatalf("mint the retiring token: %v", err)
	}
	cfg, err := proxy.LoadConfigBytes(f.rs.cfg)
	if err != nil {
		t.Fatal(err)
	}
	cfg.RunToken = old.Token
	if f.rs.cfg, err = json.Marshal(cfg); err != nil {
		t.Fatal(err)
	}
	f.rr.replaceErr = errors.New("docker: inspect agent for its proxy address: boom") // old proxy untouched

	if code := f.revive(t); code != http.StatusBadGateway {
		t.Fatalf("revive: code %d, want 502 (the old proxy was never touched)", code)
	}
	if _, verr := f.srv.cfg.Identity.Verify(ctx, old.Token, internalAudience); verr != nil {
		t.Errorf("the retiring token no longer verifies (%v); want it left alone — the old proxy it belongs to is still running", verr)
	}
}

// TestRevive_RevokesTheTokensTheReplacedProxyRenewed: a token the replaced proxy renewed since it started stays
// valid until its own expiry unless the revive revokes it. The ids the last renewal recorded (the minted token and
// the one it presented) are revoked once the old proxy is replaced, never on the kept-proxy arm, and the fresh
// token is never among them.
func TestReviveRun_RevokesTheTokensTheReplacedProxyRenewed(t *testing.T) {
	mint := func(t *testing.T, f *reviveFixture) (identity.RunIdentity, identity.RunIdentity) {
		t.Helper()
		a, err := f.srv.cfg.Identity.MintRunIdentity(context.Background(), f.run.ID, f.run.CreatedBy, f.run.CreatedBy, internalAudience, false)
		if err != nil {
			t.Fatal(err)
		}
		b, err := f.srv.cfg.Identity.MintRunIdentity(context.Background(), f.run.ID, f.run.CreatedBy, f.run.CreatedBy, internalAudience, false)
		if err != nil {
			t.Fatal(err)
		}
		f.ls.jtis = []string{a.JTI, b.JTI}
		return a, b
	}
	verifies := func(f *reviveFixture, id identity.RunIdentity) bool {
		_, err := f.srv.cfg.Identity.Verify(context.Background(), id.Token, internalAudience)
		return err == nil
	}

	t.Run("replaced proxy", func(t *testing.T) {
		f := newReviveFixture(t)
		renewed, presented := mint(t, f)
		if code := f.revive(t); code != http.StatusOK {
			t.Fatalf("revive: code %d, want 200", code)
		}
		if verifies(f, renewed) || verifies(f, presented) {
			t.Errorf("a token the replaced proxy renewed still verifies (minted %v, presented %v)", verifies(f, renewed), verifies(f, presented))
		}
		if _, verr := f.srv.cfg.Identity.Verify(context.Background(), f.newConfig(t).RunToken, internalAudience); verr != nil {
			t.Errorf("the fresh token does not verify: %v", verr)
		}
	})
	t.Run("new proxy renews during the swap", func(t *testing.T) {
		f := newReviveFixture(t)
		renewed, presented := mint(t, f)
		var next identity.RunIdentity
		f.rr.onReplace = func(cfgJSON []byte) {
			cfg, err := proxy.LoadConfigBytes(cfgJSON)
			if err != nil {
				t.Error(err)
				return
			}
			fresh, err := f.srv.cfg.Identity.Verify(context.Background(), cfg.RunToken, internalAudience)
			if err != nil {
				t.Errorf("the new proxy's token does not verify: %v", err)
				return
			}
			if next, err = f.srv.cfg.Identity.MintRunIdentity(context.Background(), f.run.ID, f.run.CreatedBy, f.run.CreatedBy, internalAudience, false); err != nil {
				t.Error(err)
				return
			}
			if ok, err := f.ls.StampRunTokenRenewed(context.Background(), f.run.ID, next.JTI, fresh.JTI); !ok || err != nil {
				t.Errorf("stamping the new proxy's renewal = %v, %v; want it recorded", ok, err)
			}
		}
		if code := f.revive(t); code != http.StatusOK {
			t.Fatalf("revive: code %d, want 200", code)
		}
		if !verifies(f, next) {
			t.Error("the token the new proxy renewed during the swap was revoked; the new proxy runs on it")
		}
		if verifies(f, renewed) || verifies(f, presented) {
			t.Errorf("a token the replaced proxy renewed still verifies (minted %v, presented %v)", verifies(f, renewed), verifies(f, presented))
		}
	})
	t.Run("old proxy renews during the swap", func(t *testing.T) {
		f := newReviveFixture(t)
		f.st.run.LostAt, f.st.run.LostReason = nil, ""
		renewed, presented := mint(t, f)
		var during *httptest.ResponseRecorder
		f.rr.onReplace = func([]byte) {
			during = renew(t, f, renewed.Token)
		}
		if code := f.revive(t); code != http.StatusOK {
			t.Fatalf("revive: code %d, want 200", code)
		}
		if during == nil || during.Code != http.StatusServiceUnavailable || strings.Contains(during.Body.String(), `"token"`) {
			t.Fatalf("the old proxy's renewal during the swap = %v; want a retryable 503 handing out no token", during)
		}
		if verifies(f, renewed) || verifies(f, presented) {
			t.Errorf("a token the replaced proxy renewed still verifies (minted %v, presented %v)", verifies(f, renewed), verifies(f, presented))
		}
	})
	t.Run("kept proxy", func(t *testing.T) {
		f := newReviveFixture(t)
		f.st.run.LostAt, f.st.run.LostReason = nil, ""
		renewed, presented := mint(t, f)
		f.rr.replaceErr = errors.New("docker: inspect agent for its proxy address: boom") // old proxy untouched
		if code := f.revive(t); code != http.StatusBadGateway {
			t.Fatalf("revive: code %d, want 502", code)
		}
		if !verifies(f, renewed) || !verifies(f, presented) {
			t.Error("a token the kept proxy renewed was revoked; the proxy still runs on it")
		}
		if w := renew(t, f, renewed.Token); w.Code != http.StatusOK {
			t.Errorf("the kept proxy's next renewal = %d %s, want 200: its lineage is handed back", w.Code, w.Body.String())
		}
	})
}

// TestReviveRun_AgentStatusProbeErrorRefuses pins that reviveNeedsAgentStart must not read "the probe failed" as "the
// agent is running". An outage run whose Status cannot be observed (a wedged
// daemon) is refused with 503, never proxy-only-revived and reported success
// while its agent might really be stopped.
func TestReviveRun_AgentStatusProbeErrorRefuses(t *testing.T) {
	f := newReviveFixture(t) // lost to an outage
	f.rr.statusErr = errors.New("docker: inspect: context deadline exceeded")
	if code := f.revive(t); code != http.StatusServiceUnavailable {
		t.Fatalf("revive: code %d, want 503 (the agent's status could not be observed)", code)
	}
	if len(f.rr.replaced) != 0 {
		t.Error("a refused revive replaced the proxy")
	}
	if lostAt, _ := f.st.lost(); lostAt == nil {
		t.Error("a refused revive cleared the lost mark")
	}
}

// TestReviveRun_UnobservableSandboxRefuses pins the revive half of A2 (#3667 F1): a runner with macOS
// VMs off answers a macOS VM run's Status with an internal wire error, which revive reads as unknown:
// 503, the proxy kept and the lost mark kept, never an agent start against a sandbox it cannot see.
func TestReviveRun_UnobservableSandboxRefuses(t *testing.T) {
	f := newReviveFixture(t) // lost to an outage
	f.rr.statusErr = &runnerwire.Error{Code: runnerwire.CodeInternal, Message: "runner: this sandbox's machine kind cannot be observed on this runner now (macOS VMs are off)"}
	if code := f.revive(t); code != http.StatusServiceUnavailable {
		t.Fatalf("revive: code %d, want 503 (the runner cannot observe the sandbox)", code)
	}
	if len(f.rr.replaced) != 0 {
		t.Error("a refused revive replaced the proxy")
	}
	if lostAt, _ := f.st.lost(); lostAt == nil {
		t.Error("a refused revive cleared the lost mark")
	}
}

// TestRevive_RescopesAStoredAllowlistFromItsGrantRow: a run dispatched under 0.8.5 stored its git_pat
// allowlist without the narrowing, which that release ignored on the grant row. The revived proxy carries
// the row's repos and access as dispatch would, and a grant whose row is gone revives as stored.
func TestRevive_RescopesAStoredAllowlistFromItsGrantRow(t *testing.T) {
	t.Run("the row's narrowing reaches the new proxy", func(t *testing.T) {
		f := newReviveFixture(t)
		cfg, err := proxy.LoadConfigBytes(f.rs.cfg)
		if err != nil {
			t.Fatal(err)
		}
		g := cfg.PATGrants["git.example"]
		if g.Access != "" || g.Repos != nil {
			t.Fatalf("fixture: the stored allowlist is already narrowed: %+v", g)
		}
		row := patGrantRow(g.GrantID, f.run.ID, "git.example")
		row.Spec.Scope = mustJSON(types.GitPATScope{Host: "git.example", SecretName: "pat-git.example",
			Repos: types.PATRepoSet("team/app"), Access: types.PATAccessRead})
		f.rs.credGrants = []types.CredentialGrant{row}
		if code := f.revive(t); code != http.StatusOK {
			t.Fatalf("revive = %d, want 200", code)
		}
		got := f.newConfig(t).PATGrants["git.example"]
		if got.Access != types.PATAccessRead || got.Repos == nil || !slices.Equal(*got.Repos, []string{"team/app"}) {
			t.Fatalf("the revived allowlist = %+v, want the row's repos and read access", got)
		}
	})
	t.Run("a grant whose row is gone revives as stored", func(t *testing.T) {
		f := newReviveFixture(t)
		f.rs.credGrants = []types.CredentialGrant{patGrantRow(uuid.New(), f.run.ID, "git.example")}
		if code := f.revive(t); code != http.StatusOK {
			t.Fatalf("revive = %d, want 200", code)
		}
		if got := f.newConfig(t).PATGrants["git.example"]; got.Access != "" || got.Repos != nil {
			t.Fatalf("the revived allowlist = %+v, want it as stored", got)
		}
	})
}

// TestRevive_NarrowedPATRefusedWhenBrokerOff: a revive re-asks dispatch's
// narrowing refusals. A run whose git_pat grant is narrowed, revived after the
// PAT broker was turned off, would keep the narrowed lane and lose the raw-mint
// refusal, so the PAT would reach the sandbox unnarrowed. It is refused instead,
// audited, with the proxy untouched. An unnarrowed grant revives broker-off as
// before (raw mint is that mode's point), and broker-on keeps the refusal set.
func TestRevive_NarrowedPATRefusedWhenBrokerOff(t *testing.T) {
	narrowed := func(t *testing.T, f *reviveFixture) uuid.UUID {
		t.Helper()
		cfg, err := proxy.LoadConfigBytes(f.rs.cfg)
		if err != nil {
			t.Fatal(err)
		}
		g := cfg.PATGrants["git.example"]
		g.Access, g.Repos = types.PATAccessRead, types.PATRepoSet("team/app")
		cfg.PATGrants["git.example"] = g
		cfg.BrokeredPATGrantIDs = append(cfg.BrokeredPATGrantIDs, g.GrantID)
		if f.rs.cfg, err = json.Marshal(cfg); err != nil {
			t.Fatal(err)
		}
		row := patGrantRow(g.GrantID, f.run.ID, "git.example")
		row.Spec.Scope = mustJSON(types.GitPATScope{Host: "git.example", SecretName: "pat-git.example", Repos: g.Repos, Access: g.Access})
		f.rs.credGrants = []types.CredentialGrant{row}
		return g.GrantID
	}

	t.Run("broker off refuses a narrowed grant", func(t *testing.T) {
		f := newReviveFixture(t)
		narrowed(t, f)
		f.srv.cfg.DisableGitPATBroker = true
		f.st.run.OperatorOwned = true // a member's run meets git_pat_broker_off_resident first
		w := do(t, f.srv, http.MethodPost, "/api/v1/runs/"+f.run.ID.String()+"/revive", adminToken, "")
		if w.Code != http.StatusConflict {
			t.Fatalf("revive = %d, want 409 (body %s)", w.Code, w.Body.String())
		}
		var body struct {
			Reason string `json:"reason"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil || body.Reason != "git_pat_narrowing_needs_broker" {
			t.Fatalf("reason = %q (err %v), want git_pat_narrowing_needs_broker", body.Reason, err)
		}
		if len(f.rr.replaced) != 0 {
			t.Fatalf("ReplaceProxy calls = %d, want none", len(f.rr.replaced))
		}
		if lostAt, _ := f.st.lost(); lostAt == nil {
			t.Error("a refused revive cleared the lost mark")
		}
		ev := f.audit.eventsFor(f.run.ID, "run.revive")
		if len(ev) != 1 || ev[0].Outcome != "failure" || leaseAuditData(t, ev[0])["reason"] != "git_pat_narrowing_needs_broker" {
			t.Fatalf("run.revive events = %+v, want one failure naming the reason", ev)
		}
	})

	t.Run("broker on keeps the narrowed grant in the refusal set", func(t *testing.T) {
		f := newReviveFixture(t)
		id := narrowed(t, f)
		if code := f.revive(t); code != http.StatusOK {
			t.Fatalf("revive = %d, want 200", code)
		}
		if got := f.newConfig(t).BrokeredPATGrantIDs; !slices.Contains(got, id) {
			t.Fatalf("BrokeredPATGrantIDs = %v, want it to hold %s", got, id)
		}
	})

	t.Run("broker off revives an unnarrowed grant", func(t *testing.T) {
		f := newReviveFixture(t)
		f.srv.cfg.DisableGitPATBroker = true
		f.st.run.OperatorOwned = true
		f.rs.credGrants = []types.CredentialGrant{patGrantRow(uuid.New(), f.run.ID, "git.example")}
		if code := f.revive(t); code != http.StatusOK {
			t.Fatalf("revive = %d, want 200", code)
		}
		if got := f.newConfig(t).BrokeredPATGrantIDs; len(got) != 0 {
			t.Fatalf("BrokeredPATGrantIDs = %v with the broker off, want none", got)
		}
	})

	t.Run("broker off refuses a member's run its unnarrowed grant", func(t *testing.T) {
		f := newReviveFixture(t)
		f.srv.cfg.DisableGitPATBroker = true
		f.rs.credGrants = []types.CredentialGrant{patGrantRow(uuid.New(), f.run.ID, "git.example")}
		w := do(t, f.srv, http.MethodPost, "/api/v1/runs/"+f.run.ID.String()+"/revive", adminToken, "")
		var body struct {
			Reason string `json:"reason"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &body); w.Code != http.StatusConflict || err != nil || body.Reason != reasonGitPATBrokerOffResident {
			t.Fatalf("revive = %d %s, want 409 %s", w.Code, w.Body.String(), reasonGitPATBrokerOffResident)
		}
		if len(f.rr.replaced) != 0 {
			t.Fatalf("ReplaceProxy calls = %d, want none", len(f.rr.replaced))
		}
	})

	// On the owner's own revive the operator bit is their session role now, as
	// dispatch reads it, so an SSO admin's run (OperatorOwned false) revives
	// unless GovernAdminRuns governs it.
	for _, c := range []struct {
		name, role string
		govern     bool
		want       int
	}{
		{"admin", oidc.RoleAdmin, false, http.StatusOK},
		{"user", oidc.RoleUser, false, http.StatusConflict},
		{"admin under GovernAdminRuns", oidc.RoleAdmin, true, http.StatusConflict},
	} {
		role, want := c.role, c.want
		t.Run("broker off on the owner's own revive as "+c.name, func(t *testing.T) {
			f := newReviveFixture(t)
			f.srv.cfg.DisableGitPATBroker = true
			f.srv.cfg.GovernAdminRuns = c.govern
			f.rs.credGrants = []types.CredentialGrant{patGrantRow(uuid.New(), f.run.ID, "git.example")}
			r := httptest.NewRequest(http.MethodPost, "/api/v1/runs/"+f.run.ID.String()+"/revive", nil)
			rctx := chi.NewRouteContext()
			rctx.URLParams.Add("id", f.run.ID.String())
			r = r.WithContext(context.WithValue(withOIDCRole(withOIDCHuman(r.Context(), f.run.CreatedBy), role), chi.RouteCtxKey, rctx))
			w := httptest.NewRecorder()
			f.srv.handleReviveRun(w, r)
			if w.Code != want {
				t.Fatalf("revive = %d %s, want %d", w.Code, w.Body.String(), want)
			}
			if replaced := len(f.rr.replaced); (want == http.StatusOK) != (replaced == 1) {
				t.Fatalf("ReplaceProxy calls = %d on a %d revive", replaced, want)
			}
		})
	}
}

// TestReviveRun_AzureCLIDoorUnderAResourceManagerDeny: a remote run with the
// Azure CLI door whose owner's profile now denies Resource Manager is refused
// before its claim, with its proxy and its stored config as they were. Dropping
// the credential and keeping the door gave it a proxy that exits at config
// load, so a run with no egress at all. The same run under an unchanged profile
// revives with its door, and a run dispatched under the deny (no door, the lane's
// hosts closed) revives with the deny and with no entry for the Entra host.
func TestReviveRun_AzureCLIDoorUnderAResourceManagerDeny(t *testing.T) {
	arm, login := armscope.Host+":443", proxy.AzureLoginHost+":443"
	cases := map[string]struct {
		door, deny, live bool
		code             int
		ceil             []string // the ceiling's denied entries when it is not the bare Resource Manager host
	}{
		"the profile is unchanged":                    {door: true, code: http.StatusOK},
		"the profile now denies Resource Manager":     {door: true, deny: true, code: http.StatusConflict},
		"it does on a live run too":                   {door: true, deny: true, live: true, code: http.StatusConflict},
		"the profile already denied it at dispatch":   {deny: true, code: http.StatusOK},
		"a wildcard entry covers it":                  {door: true, deny: true, code: http.StatusConflict, ceil: []string{"*.azure.com"}},
		"a port-qualified entry covers it":            {door: true, deny: true, code: http.StatusConflict, ceil: []string{armscope.Host + ":443"}},
		"a ceiling that denies only the sign-in host": {door: true, code: http.StatusOK, ceil: []string{proxy.AzureLoginHost}},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			f := newReviveFixture(t)
			f.st.run.Placement = types.PlacementRemote
			pc := runner.ProxyConfig{RunToken: "old-token", ControlPlaneURL: "http://127.0.0.1:8081", MITMCACertPEM: "ca-cert", MITMCAKeyPEM: "ca-key",
				Policy: types.RunPolicySpec{AllowedDomains: []string{"api.anthropic.com"}}}
			if tc.door {
				pc.Policy.AllowedDomains = append(pc.Policy.AllowedDomains, arm, login)
				pc.AzureARM = &proxy.AzureARMGrant{TenantID: "tenant-1", Subscriptions: []string{azCLISubA}}
				pc.Injection = []runner.InjectionGrant{{GrantID: uuid.New(), Rule: egress.InjectionRule{Host: armscope.Host, Header: "Authorization",
					Format: "Bearer %s", SecretName: cliSecretName(uuid.NewString(), providerEntraPart), RequireTLS: true}}}
			} else if tc.deny {
				pc.Policy.DeniedDomains = []string{armscope.Host}
			}
			stored, err := runner.BuildProxyConfig(f.run.ID, pc, runner.ProxyListenPort)
			if err != nil {
				t.Fatal(err)
			}
			f.rs.cfg = stored
			if tc.deny || len(tc.ceil) > 0 {
				deny := []string{armscope.Host}
				if len(tc.ceil) > 0 {
					deny = tc.ceil
				}
				f.rs.profiles[0].Ceiling.DeniedDomains = append(f.rs.profiles[0].Ceiling.DeniedDomains, deny...)
			}
			if tc.live {
				f.st.run.LostAt, f.st.run.LostReason = nil, ""
			}
			w := do(t, f.srv, http.MethodPost, "/api/v1/runs/"+f.run.ID.String()+"/revive", adminToken, "")
			if w.Code != tc.code {
				t.Fatalf("revive: code %d (%s), want %d", w.Code, w.Body.String(), tc.code)
			}
			if tc.code != http.StatusOK {
				if got := errorReason(w); got != "revive_ceiling_denies_azure_cli" {
					t.Errorf("reason = %q, want the literal %q", got, "revive_ceiling_denies_azure_cli")
				}
				if ev := f.audit.eventsFor(f.run.ID, "run.revive"); len(ev) != 1 || ev[0].Outcome != "denied" || leaseAuditData(t, ev[0])["reason"] != "revive_ceiling_denies_azure_cli" {
					t.Errorf("run.revive rows = %+v, want one denied row naming the ceiling reason", ev)
				}
				if lostAt, _ := f.st.lost(); len(f.rr.replaced) != 0 || (lostAt == nil) != tc.live || string(f.rs.cfg) != string(stored) {
					t.Errorf("replaced %d, lost_at %v, stored config changed %v; want the proxy, the run and its stored config as they were",
						len(f.rr.replaced), lostAt, string(f.rs.cfg) != string(stored))
				}
				return
			}
			cfg := f.newConfig(t) // loads: the door has its one credential, or there is no door
			rules := 0
			for _, in := range cfg.Injection {
				if hostEqual(in.Host, armscope.Host) {
					rules++
				}
			}
			if (cfg.AzureARM != nil) != tc.door || (rules == 1) != tc.door {
				t.Errorf("door %+v, Resource Manager rules %d; want door=%v with its one credential", cfg.AzureARM, rules, tc.door)
			}
			if tc.deny != ceilingDenies(cfg.Policy.DeniedDomains, armscope.Host) {
				t.Errorf("denied domains = %v; want Resource Manager denied = %v", cfg.Policy.DeniedDomains, tc.deny)
			}
			if want := pc.Policy.AllowedDomains; !slices.Equal(cfg.Policy.AllowedDomains, want) {
				t.Errorf("allowed domains = %v, want %v: a revive opens no host", cfg.Policy.AllowedDomains, want)
			}
		})
	}
}

// TestReviveRun_AConfigTheProxyWouldRefuseIsRefusedBeforeTheClaim: the revive
// loads the config it is about to hand the new proxy. One the proxy would exit
// on (here the deployment's trusted CA, which the revive writes into it) is
// refused while the run still has what it had, never after its proxy is gone.
func TestReviveRun_AConfigTheProxyWouldRefuseIsRefusedBeforeTheClaim(t *testing.T) {
	f := newReviveFixture(t)
	f.srv.cfg.TrustedCAPEM = "not a certificate"
	w := do(t, f.srv, http.MethodPost, "/api/v1/runs/"+f.run.ID.String()+"/revive", adminToken, "")
	if w.Code != http.StatusConflict || errorReason(w) != "revive_config_does_not_load" {
		t.Fatalf("revive: %d %s, want 409 revive_config_does_not_load", w.Code, w.Body.String())
	}
	if lostAt, _ := f.st.lost(); len(f.rr.replaced) != 0 || lostAt == nil {
		t.Errorf("replaced %d, lost_at %v; want no proxy replaced and the run still lost", len(f.rr.replaced), lostAt)
	}
}

// renew is the proxy's token renewal, sent where the proxy sends it: the internal listener.
func renew(t *testing.T, f *reviveFixture, token string) *httptest.ResponseRecorder {
	t.Helper()
	internal := func(tb testing.TB, _ http.Handler) http.Handler { return panicFails(tb, f.srv.InternalHandler()) }
	return doVia(t, internal, f.srv, http.MethodPost, "/api/v1/internal/token/renew", token, "")
}
