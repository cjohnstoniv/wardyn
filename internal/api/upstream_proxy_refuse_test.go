// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/egress/proxy"
	"github.com/cjohnstoniv/wardyn/internal/secretstore"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// readFailSecrets is a secret store whose read of the upstream proxy's secret fails with err (a store that is
// unavailable, cannot decrypt, or whose read was cancelled); every other read is the in-memory store's.
type readFailSecrets struct {
	*memSecrets
	err error
}

const upstreamSecretName = "corp-proxy-url"

func failingUpstreamSecret(err error) readFailSecrets {
	return readFailSecrets{memSecrets: &memSecrets{m: map[string][]byte{}}, err: err}
}

func (s readFailSecrets) Get(ctx context.Context, name string) ([]byte, error) {
	if name == upstreamSecretName {
		return nil, s.err
	}
	return s.memSecrets.Get(ctx, name)
}
func (s readFailSecrets) For(string) secretstore.Store { return s }

// A site that names an upstream proxy that cannot be resolved refuses the run, with the failure's own reason on the
// run.upstream_proxy.resolve row, and a sentence that carries neither the secret's value nor the store's error text.
func TestResolveRunUpstreamProxyRefusesWhatItCannotResolve(t *testing.T) {
	const storeText = "vault sealed: token abc123"
	secretRef := types.SiteConfig{UpstreamProxySecretRef: upstreamSecretName}
	holding := func(v string) secretstore.Store {
		return &memSecrets{m: map[string][]byte{upstreamSecretName: []byte(v)}}
	}
	for _, tc := range []struct {
		name   string
		sc     types.SiteConfig
		store  secretstore.Store
		reason string
	}{
		{"a secret read error", secretRef, failingUpstreamSecret(errors.New(storeText)), "secret-read-failed"},
		{"the store unavailable", secretRef, failingUpstreamSecret(secretstore.ErrUnavailable), "secret-read-failed"},
		{"a cancelled read", secretRef, failingUpstreamSecret(context.Canceled), "secret-read-failed"},
		{"a secret that does not exist", secretRef, &memSecrets{m: map[string][]byte{}}, "secret-not-found"},
		{"a reserved secret name", types.SiteConfig{UpstreamProxySecretRef: "wardyn-signing-key"}, holding("http://proxy.corp:3128"), "reserved-secret-name"},
		{"no secret store", secretRef, nil, "no-secret-store"},
		{"an https value in the secret", secretRef, holding("https://user:SECRETPW@proxy.corp:8443"), "unsupported-scheme"},
		{"a value the proxy's loader refuses", secretRef, holding("http://user:SECRETPW@proxy.corp:0"), "unloadable-upstream-url"},
		{"an https plain URL", types.SiteConfig{UpstreamProxyURL: "https://proxy.corp:8443"}, nil, "unsupported-scheme"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			h.srv.cfg.Secrets = tc.store
			runID := uuid.New()
			got, refused := h.srv.resolveRunUpstreamProxy(context.Background(), runID, tc.sc, nil, "")
			if got != "" || refused == nil || refused.reason != tc.reason {
				t.Fatalf("resolveRunUpstreamProxy = (%q, %v), want (\"\", refusal %s)", got, refused, tc.reason)
			}
			ev := findAudit(h.audit.snapshot(), runID, "run.upstream_proxy.resolve", "failure")
			var data struct {
				InEffect *bool  `json:"in_effect"`
				Reason   string `json:"reason"`
			}
			if ev == nil || json.Unmarshal(ev.Data, &data) != nil || data.InEffect == nil || *data.InEffect || data.Reason != tc.reason {
				t.Fatalf("the resolve row = %+v, want a failure with in_effect false and reason %s", ev, tc.reason)
			}
			for _, sentence := range []string{refused.sentence(false), refused.sentence(true), refused.Error(), string(ev.Data)} {
				if strings.Contains(sentence, "abc123") || strings.Contains(sentence, "SECRETPW") {
					t.Errorf("%q carries the secret's value or the store's error text", sentence)
				}
			}
			if s := refused.sentence(false); !strings.HasPrefix(s, "This run was not started: the site's upstream proxy could not be resolved (") || !strings.Contains(s, "Site settings") {
				t.Errorf("dispatch sentence = %q", s)
			}
			if _, ok := upstreamProxyUnresolvedWords[tc.reason]; !ok {
				t.Errorf("reason %s has no plain-words entry", tc.reason)
			}
		})
	}
}

// A site config that could not be read is refused too when it reaches the resolve (dispatch refuses it earlier).
func TestResolveRunUpstreamProxyRefusesAnUnreadableSiteConfig(t *testing.T) {
	h := newHarness(t)
	runID := uuid.New()
	got, refused := h.srv.resolveRunUpstreamProxy(context.Background(), runID, types.SiteConfig{}, errors.New("pool is down"), "")
	if got != "" || refused == nil || refused.reason != "site-config-read-error" {
		t.Fatalf("resolveRunUpstreamProxy = (%q, %v), want a site-config-read-error refusal", got, refused)
	}
	if ev := findAudit(h.audit.snapshot(), runID, "run.upstream_proxy.resolve", "failure"); ev == nil {
		t.Fatalf("no failure row; events=%s", auditDump(h.audit.snapshot(), runID))
	}
}

// Dispatch fails the run with the typed reason and the fixed sentence when the upstream proxy's secret cannot be read,
// and no sandbox, so no proxy config of any kind, is created for it.
func TestDispatchFailsARunWhoseUpstreamProxySecretCannotBeRead(t *testing.T) {
	srv, ls, rec, run := localDispatchFixture(t, types.PlacementRemote)
	ls.dispatchTestStore.state = types.RunPending
	sc := types.SiteConfig{UpstreamProxySecretRef: upstreamSecretName}
	srv.cfg.Store = siteConfigDispatchStore{localDispatchStore: ls, sc: &sc}
	srv.cfg.Secrets = failingUpstreamSecret(errors.New("vault sealed: token abc123"))
	srv.dispatchRun(context.Background(), run, ceilingForDispatch(governanceCeiling{}, adoEntraUngraded(), bedrockCredUngraded()), dispatchParams{
		RunToken: "run-token", Image: "busybox:latest", Interactive: true,
		Policy: types.RunPolicySpec{MinConfinementClass: types.CC1},
	})
	if got := ls.dispatchTestStore.State(); got != types.RunFailed {
		t.Fatalf("run state = %s, want failed; events=%s", got, auditDump(rec.snapshot(), run.ID))
	}
	want := (&upstreamProxyUnresolved{reason: "secret-read-failed"}).sentence(false)
	if got := ls.dispatchTestStore.FailureHint(); got != want {
		t.Errorf("failure hint = %q, want %q", got, want)
	}
	ev := findAudit(rec.snapshot(), run.ID, "run.dispatch", "failure")
	if ev == nil || !strings.Contains(string(ev.Data), `"reason":"`+reasonUpstreamProxyUnresolved+`"`) {
		t.Errorf("run.dispatch failure row = %+v, want reason %s; events=%s", ev, reasonUpstreamProxyUnresolved, auditDump(rec.snapshot(), run.ID))
	}
	if row := findAudit(rec.snapshot(), run.ID, "run.upstream_proxy.resolve", "failure"); row == nil || !strings.Contains(string(row.Data), `"reason":"secret-read-failed"`) {
		t.Errorf("run.upstream_proxy.resolve row = %+v, want reason secret-read-failed", row)
	}
	rn := srv.cfg.Runner.(*fakeRunner)
	rn.mu.Lock()
	defer rn.mu.Unlock()
	if rn.createCalls != 0 {
		t.Errorf("CreateSandbox was called %d times, want none: the run goes nowhere without its proxy", rn.createCalls)
	}
}

// A revive of a run on the organisation's own executor is refused, before its claim, when the upstream proxy cannot be
// resolved: 409 with the typed reason, never a config with the stored (or an empty) upstream. A site with none
// configured still revives with direct egress.
func TestReviveRefusesAnUnresolvedUpstreamProxy(t *testing.T) {
	srv, ls, rec, run := localDispatchFixture(t, types.PlacementRemote)
	sc := types.SiteConfig{UpstreamProxySecretRef: upstreamSecretName}
	srv.cfg.Store = siteConfigDispatchStore{localDispatchStore: ls, sc: &sc}
	srv.cfg.Secrets = failingUpstreamSecret(errors.New("vault sealed: token abc123"))
	cfg := &proxy.Config{RunID: run.ID, UpstreamProxyURL: "http://old.corp:3128"}
	err := srv.refreshDeploymentConfig(context.Background(), run, cfg)
	var unresolved *upstreamProxyUnresolved
	if !errors.As(err, &unresolved) || unresolved.reason != "secret-read-failed" {
		t.Fatalf("refreshDeploymentConfig = %v, want an unresolved upstream proxy refusal (secret-read-failed)", err)
	}
	rev := unresolved.reviveRefusal()
	if rev.status != http.StatusConflict || rev.reason != reasonUpstreamProxyUnresolved || !strings.HasPrefix(rev.msg, "This run was not revived: ") || strings.Contains(rev.msg, "abc123") {
		t.Errorf("revive refusal = %+v", rev)
	}
	if row := findAudit(rec.snapshot(), run.ID, "run.upstream_proxy.resolve", "failure"); row == nil {
		t.Errorf("no run.upstream_proxy.resolve failure row; events=%s", auditDump(rec.snapshot(), run.ID))
	}
	sc = types.SiteConfig{}
	cfg = &proxy.Config{RunID: run.ID}
	if err := srv.refreshDeploymentConfig(context.Background(), run, cfg); err != nil || cfg.UpstreamProxyURL != "" {
		t.Errorf("a site with no upstream proxy: err %v, upstream %q, want a revive with direct egress", err, cfg.UpstreamProxyURL)
	}
}

// reviveOwnerRecheck, the revive's pre-claim re-check, refuses a run on the organisation's own executor when the
// site's upstream proxy secret cannot be read: 409 with the typed reason and the revive sentence, and a run.revive
// denied row. A site with no upstream proxy is not refused for it.
func TestReviveOwnerRecheckRefusesAnUnresolvedUpstreamProxy(t *testing.T) {
	f := newComponentFixture(t)
	f.srv.cfg.Store = reviveTrustStore{localPlanTestStore{f.st}}
	f.st.siteConfig = types.SiteConfig{UpstreamProxySecretRef: upstreamSecretName}
	f.srv.cfg.Secrets = readFailSecrets{memSecrets: f.srv.cfg.Secrets.(*memSecrets), err: errors.New("vault sealed: token abc123")}
	run := types.AgentRun{ID: uuid.New(), CreatedBy: capSub, Placement: types.PlacementRemote}
	ref := f.srv.reviveOwnerRecheck(context.Background(), run, &proxy.Config{RunID: run.ID}, types.ActorSystem, "wardynd")
	if ref == nil || ref.status != http.StatusConflict || ref.reason != reasonUpstreamProxyUnresolved ||
		!strings.HasPrefix(ref.msg, "This run was not revived: ") || strings.Contains(ref.msg, "abc123") {
		t.Fatalf("revive recheck = %+v, want 409 %s with the revive sentence", ref, reasonUpstreamProxyUnresolved)
	}
	if ev := findAudit(f.rec.snapshot(), run.ID, "run.revive", "denied"); ev == nil || !strings.Contains(string(ev.Data), reasonUpstreamProxyUnresolved) {
		t.Errorf("run.revive denied row = %+v, want reason %s; events=%s", ev, reasonUpstreamProxyUnresolved, auditDump(f.rec.snapshot(), run.ID))
	}
	f.st.siteConfig = types.SiteConfig{}
	if ref := f.srv.reviveOwnerRecheck(context.Background(), run, &proxy.Config{RunID: run.ID}, types.ActorSystem, "wardynd"); ref != nil && ref.reason == reasonUpstreamProxyUnresolved {
		t.Errorf("a site with no upstream proxy was refused for it: %+v", ref)
	}
}
