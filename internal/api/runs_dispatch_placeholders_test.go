// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/secretmask"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// grantRecStore records the grants dispatch authors.
type grantRecStore struct {
	*dispatchTestStore
	mu      sync.Mutex
	created []types.CredentialGrant
}

func (s *grantRecStore) CreateGrant(_ context.Context, g types.CredentialGrant) (types.CredentialGrant, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.created = append(s.created, g)
	return g, nil
}

const placeholderHost = "api.corp.test"

// hostScoped is g with the scope's optional host set.
func hostScoped(t *testing.T, g types.GrantSpec) types.GrantSpec {
	t.Helper()
	var sc map[string]any
	if err := json.Unmarshal(g.Scope, &sc); err != nil {
		t.Fatal(err)
	}
	sc["host"] = placeholderHost
	g.Scope = mustJSON(sc)
	return g
}

// placeholderDispatch dispatches policy with both placeholder switches set to
// on, returning the sandbox spec and the grants dispatch authored.
func placeholderDispatch(t *testing.T, on bool, grants ...types.GrantSpec) (runner.SandboxSpec, []types.CredentialGrant, *recRecorder) {
	t.Helper()
	rn := &fakeRunner{}
	srv, st, audit, run := dispatchTeardownFixture(t, rn, types.RunPending)
	run.Task, run.CreatedBy = "", fileOwner
	st.run = run
	rec := &grantRecStore{dispatchTestStore: st}
	_, sec, _ := fileSecretServer(t)
	srv.cfg.Store, srv.cfg.Secrets, srv.cfg.MaskRegistry = rec, sec, secretmask.NewRegistry()
	srv.cfg.EnvSecretPlaceholders, srv.cfg.FileSecretPlaceholders = on, on
	dispatchOf(srv, run, types.RunPolicySpec{AllowedDomains: []string{placeholderHost}, EligibleGrants: grants})
	if rn.createCalls != 1 {
		t.Fatalf("the sandbox was not created; events: %s", auditDump(audit.events, run.ID))
	}
	return rn.lastSpec, rec.created, audit
}

func agentFile(spec runner.SandboxSpec, file string) string {
	for _, f := range spec.ManagedFiles {
		if f.Path == runner.ComponentSecretDir+"/"+file {
			return string(f.Content)
		}
	}
	return "<absent>"
}

// Off, a host on the scope changes nothing: the sandbox gets the values, the
// proxy no rule and no interception, exactly as a scope without one.
func TestSecretPlaceholders_OffDeliversTheValueAsBefore(t *testing.T) {
	env, file := envSecretGrant("CORP_TOKEN", "corp-token"), fileSecretGrant("api-token", "deploy-token", true)
	plain, _, _ := placeholderDispatch(t, false, env, file)
	hosted, created, _ := placeholderDispatch(t, false, hostScoped(t, env), hostScoped(t, file))
	if plain.SecretEnv["CORP_TOKEN"] != fileOperValue || agentFile(plain, "api-token") != fileOwnValue {
		t.Fatalf("baseline: CORP_TOKEN %q, api-token %q; want the values", plain.SecretEnv["CORP_TOKEN"], agentFile(plain, "api-token"))
	}
	if hosted.SecretEnv["CORP_TOKEN"] != plain.SecretEnv["CORP_TOKEN"] || agentFile(hosted, "api-token") != agentFile(plain, "api-token") {
		t.Errorf("off with a host: CORP_TOKEN %q, api-token %q; want the baseline's", hosted.SecretEnv["CORP_TOKEN"], agentFile(hosted, "api-token"))
	}
	if len(created) != 0 || len(hosted.ProxyConfig.Injection) != len(plain.ProxyConfig.Injection) ||
		!slices.Equal(hosted.ProxyConfig.MITMHosts, plain.ProxyConfig.MITMHosts) || hosted.ProxyConfig.MITMCACertPEM != "" {
		t.Errorf("off with a host authored %d grants, injections %+v, MITM %v; want none", len(created), hosted.ProxyConfig.Injection, hosted.ProxyConfig.MITMHosts)
	}
}

// On, each host-scoped value is replaced by a placeholder that the run's
// proxy fills on requests to the host, and the value is in neither the env
// nor the file; a grant with no host is delivered as before.
func TestSecretPlaceholders_OnKeepsTheValueAtTheProxy(t *testing.T) {
	spec, created, audit := placeholderDispatch(t, true,
		hostScoped(t, envSecretGrant("CORP_TOKEN", "operator-only")),
		hostScoped(t, fileSecretGrant("api-token", "deploy-token", true)),
		envSecretGrant("PLAIN_TOKEN", "corp-token"),
		hostScoped(t, envSecretGrant("MULTI_TOKEN", "corp-token")))
	if spec.SecretEnv["MULTI_TOKEN"] != fileOperValue {
		t.Errorf("MULTI_TOKEN = %q, want the value: its host already carries CORP_TOKEN's credential", spec.SecretEnv["MULTI_TOKEN"])
	}
	if spec.SecretEnv["PLAIN_TOKEN"] != fileOperValue {
		t.Errorf("PLAIN_TOKEN = %q, want the value: a grant with no host is untouched", spec.SecretEnv["PLAIN_TOKEN"])
	}
	// The env grant is placed first and takes the host; the file grant finds
	// it carrying a credential and is delivered as before (one per host).
	ph := spec.SecretEnv["CORP_TOKEN"]
	if !strings.HasPrefix(ph, secretPlaceholderPrefix) {
		t.Fatalf("CORP_TOKEN = %q, want a placeholder", ph)
	}
	if got := agentFile(spec, "api-token"); got != fileOwnValue {
		t.Errorf("api-token = %q, want the value: its host already carries the env grant's credential", got)
	}
	i := slices.IndexFunc(spec.ProxyConfig.Injection, func(in runner.InjectionGrant) bool { return in.Rule.Placeholder == ph })
	if i < 0 {
		t.Fatalf("no injection fills %q: %+v", ph, spec.ProxyConfig.Injection)
	}
	in := spec.ProxyConfig.Injection[i]
	if in.Rule.Host != placeholderHost || in.Rule.SecretName != "operator-only" || in.Rule.Format != "%s" || !in.Rule.RequireTLS {
		t.Errorf("rule = %+v, want the host, the secret, the raw value and TLS only", in.Rule)
	}
	if !slices.Contains(spec.ProxyConfig.MITMHosts, placeholderHost+":443") || spec.ProxyConfig.MITMCACertPEM == "" {
		t.Errorf("MITM hosts %v (CA set %v), want the host intercepted", spec.ProxyConfig.MITMHosts, spec.ProxyConfig.MITMCACertPEM != "")
	}
	if len(created) != 1 || created[0].ID != in.GrantID || created[0].Spec.Kind != types.GrantAPIKey || created[0].Spec.OwnerOnly {
		t.Errorf("authored grants %+v, want the one api_key grant, read from the env grant's namespace", created)
	}
	for _, v := range spec.Env {
		if strings.Contains(v, fileOtherValue) {
			t.Error("Env carries the placed value")
		}
	}
	var outcomes []string
	for _, ev := range audit.events {
		if ev.Action == "run.secret_placeholder.resolve" {
			outcomes = append(outcomes, ev.Outcome)
		}
	}
	if !slices.Equal(outcomes, []string{"success", "failure", "failure"}) {
		t.Errorf("run.secret_placeholder.resolve outcomes %v, want CORP_TOKEN placed and the other two fallbacks recorded", outcomes)
	}
}

// A value saved with echo or an editor ends in one line break: it is placed, and the sink injects it
// without the break. A line break inside a value cannot ride a header, so that value goes in as before.
func TestSecretPlaceholders_LineBreaks(t *testing.T) {
	for _, tc := range []struct {
		name, value string
		placed      bool
	}{
		{"trailing LF", "one-line-value-0001\n", true},
		{"trailing CRLF", "one-line-value-0001\r\n", true},
		{"inner break", "two-line\nvalue-0001", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rn := &fakeRunner{}
			srv, st, audit, run := dispatchTeardownFixture(t, rn, types.RunPending)
			run.Task = ""
			st.run = run
			srv.cfg.Store, srv.cfg.MaskRegistry = &grantRecStore{dispatchTestStore: st}, secretmask.NewRegistry()
			srv.cfg.Secrets = &memSecrets{m: map[string][]byte{"break-token": []byte(tc.value)}}
			srv.cfg.EnvSecretPlaceholders = true
			dispatchOf(srv, run, types.RunPolicySpec{AllowedDomains: []string{placeholderHost},
				EligibleGrants: []types.GrantSpec{hostScoped(t, envSecretGrant("BREAK_TOKEN", "break-token"))}})
			events := audit.snapshot()
			if rn.createCalls != 1 {
				t.Fatalf("the sandbox was not created; events: %s", auditDump(events, run.ID))
			}
			if got := rn.lastSpec.SecretEnv["BREAK_TOKEN"]; strings.HasPrefix(got, secretPlaceholderPrefix) != tc.placed {
				t.Errorf("BREAK_TOKEN = %q, placed = %v", got, tc.placed)
			}
			ev := findAudit(events, run.ID, "run.secret_placeholder.resolve", map[bool]string{true: "success", false: "failure"}[tc.placed])
			if ev == nil {
				t.Fatalf("no run.secret_placeholder.resolve row for placed = %v; events: %s", tc.placed, auditDump(events, run.ID))
			}
			if !tc.placed && !strings.Contains(string(ev.Data), "more than one line") {
				t.Errorf("fallback row %s, want the line-break reason", ev.Data)
			}
		})
	}
}

// The file arm on its own host: the file holds the placeholder.
func TestSecretPlaceholders_OnPlacesAFile(t *testing.T) {
	spec, created, _ := placeholderDispatch(t, true, hostScoped(t, fileSecretGrant("api-token", "deploy-token", true)))
	ph := agentFile(spec, "api-token")
	if !strings.HasPrefix(ph, secretPlaceholderPrefix) || len(created) != 1 || !created[0].Spec.OwnerOnly {
		t.Fatalf("api-token = %q with grants %+v; want a placeholder filled from the owner's own row", ph, created)
	}
	if !slices.ContainsFunc(spec.ProxyConfig.Injection, func(in runner.InjectionGrant) bool { return in.Rule.Placeholder == ph }) ||
		!slices.Contains(spec.ProxyConfig.MITMHosts, placeholderHost+":443") {
		t.Errorf("injections %+v, MITM %v; want the file's placeholder filled on the host", spec.ProxyConfig.Injection, spec.ProxyConfig.MITMHosts)
	}
}

// An authored api_key scope may not set placeholder, and a secret's host
// must be a bare host.
func TestSecretPlaceholders_WriteTimeRules(t *testing.T) {
	for name, g := range map[string]types.GrantSpec{
		"api_key placeholder": {Kind: types.GrantAPIKey, Scope: mustJSON(map[string]any{"host": "a.test", "secret_name": "k", "placeholder": "x"})},
		"env host with port":  {Kind: types.GrantEnvSecret, Scope: mustJSON(map[string]any{"name": "T", "secret_name": "k", "host": "a.test:8443"})},
		"file host wildcard":  {Kind: types.GrantFileSecret, Scope: mustJSON(map[string]any{"file": "t", "secret_name": "k", "host": "*.a.test"})},
	} {
		if err := validateEligibleGrantMode(0, g, true); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	for name, g := range map[string]types.GrantSpec{
		"env host":  {Kind: types.GrantEnvSecret, Scope: mustJSON(map[string]any{"name": "T", "secret_name": "k", "host": "a.test"})},
		"file host": {Kind: types.GrantFileSecret, Scope: mustJSON(map[string]any{"file": "t", "secret_name": "k", "host": "a.test"})},
	} {
		if err := validateEligibleGrantMode(0, g, true); err != nil {
			t.Errorf("%s: refused: %v", name, err)
		}
	}
}

// Two file_secret grants naming one file, each on its own host: the file holds the placeholder of the
// grant that delivered it, filled on that grant's host from its secret, and the other grant authors
// nothing, whether it was skipped as a duplicate or failed to resolve.
func TestSecretPlaceholders_DuplicateFileUsesTheDeliveringGrant(t *testing.T) {
	const hostA, hostB = "a.corp.test", "b.corp.test"
	on := func(g types.GrantSpec, host string) types.GrantSpec {
		var sc map[string]any
		if err := json.Unmarshal(g.Scope, &sc); err != nil {
			t.Fatal(err)
		}
		sc["host"] = host
		g.Scope = mustJSON(sc)
		return g
	}
	for name, tc := range map[string]struct {
		grants     []types.GrantSpec
		host, from string
	}{
		"both resolve": {[]types.GrantSpec{on(fileSecretGrant("api-token", "deploy-token", true), hostA),
			on(fileSecretGrant("api-token", "corp-token", false), hostB)}, hostA, "deploy-token"},
		"the first fails": {[]types.GrantSpec{on(fileSecretGrant("api-token", "no-such-secret", false), hostA),
			on(fileSecretGrant("api-token", "deploy-token", true), hostB)}, hostB, "deploy-token"},
	} {
		t.Run(name, func(t *testing.T) {
			rn := &fakeRunner{}
			srv, st, audit, run := dispatchTeardownFixture(t, rn, types.RunPending)
			run.Task, run.CreatedBy = "", fileOwner
			st.run = run
			rec := &grantRecStore{dispatchTestStore: st}
			_, sec, _ := fileSecretServer(t)
			srv.cfg.Store, srv.cfg.Secrets, srv.cfg.MaskRegistry = rec, sec, secretmask.NewRegistry()
			srv.cfg.FileSecretPlaceholders = true
			dispatchOf(srv, run, types.RunPolicySpec{AllowedDomains: []string{hostA, hostB}, EligibleGrants: tc.grants})
			if rn.createCalls != 1 {
				t.Fatalf("the sandbox was not created; events: %s", auditDump(audit.snapshot(), run.ID))
			}
			ph := agentFile(rn.lastSpec, "api-token")
			i := slices.IndexFunc(rn.lastSpec.ProxyConfig.Injection, func(in runner.InjectionGrant) bool { return in.Rule.Placeholder == ph })
			if !strings.HasPrefix(ph, secretPlaceholderPrefix) || i < 0 {
				t.Fatalf("api-token = %q with injections %+v; want a placeholder the proxy fills", ph, rn.lastSpec.ProxyConfig.Injection)
			}
			if rule := rn.lastSpec.ProxyConfig.Injection[i].Rule; rule.Host != tc.host || rule.SecretName != tc.from {
				t.Errorf("the file's placeholder fills %s from %s, want %s from %s: the grant that delivered the file", rule.Host, rule.SecretName, tc.host, tc.from)
			}
			if len(rec.created) != 1 {
				t.Errorf("authored %d placeholder grants %+v, want only the delivering grant's", len(rec.created), rec.created)
			}
		})
	}
}

// Two env_secret grants naming one variable, the first of which delivers nothing: the variable's placeholder is the
// delivering grant's, filled on its host from its secret and authored with its owner-only setting, whether the earlier
// grant failed to resolve or names no host.
func TestSecretPlaceholders_DuplicateEnvUsesTheDeliveringGrant(t *testing.T) {
	const hostA, hostB = "a.corp.test", "b.corp.test"
	on := func(g types.GrantSpec, host string, ownerOnly bool) types.GrantSpec {
		var sc map[string]any
		if err := json.Unmarshal(g.Scope, &sc); err != nil {
			t.Fatal(err)
		}
		sc["host"] = host
		g.Scope, g.OwnerOnly = mustJSON(sc), ownerOnly
		return g
	}
	for name, grants := range map[string][]types.GrantSpec{
		"the first fails": {on(envSecretGrant("CORP_TOKEN", "no-such-secret"), hostA, false),
			on(envSecretGrant("CORP_TOKEN", "deploy-token"), hostB, true)},
		"the first names no host": {envSecretGrant("CORP_TOKEN", "no-such-secret"),
			on(envSecretGrant("CORP_TOKEN", "deploy-token"), hostB, true)},
	} {
		t.Run(name, func(t *testing.T) {
			rn := &fakeRunner{}
			srv, st, audit, run := dispatchTeardownFixture(t, rn, types.RunPending)
			run.Task, run.CreatedBy = "", fileOwner
			st.run = run
			rec := &grantRecStore{dispatchTestStore: st}
			_, sec, _ := fileSecretServer(t)
			srv.cfg.Store, srv.cfg.Secrets, srv.cfg.MaskRegistry = rec, sec, secretmask.NewRegistry()
			srv.cfg.EnvSecretPlaceholders = true
			dispatchOf(srv, run, types.RunPolicySpec{AllowedDomains: []string{hostA, hostB}, EligibleGrants: grants})
			if rn.createCalls != 1 {
				t.Fatalf("the sandbox was not created; events: %s", auditDump(audit.snapshot(), run.ID))
			}
			ph := rn.lastSpec.SecretEnv["CORP_TOKEN"]
			i := slices.IndexFunc(rn.lastSpec.ProxyConfig.Injection, func(in runner.InjectionGrant) bool { return in.Rule.Placeholder == ph })
			if !strings.HasPrefix(ph, secretPlaceholderPrefix) || i < 0 {
				t.Fatalf("CORP_TOKEN = %q with injections %+v; want a placeholder the proxy fills", ph, rn.lastSpec.ProxyConfig.Injection)
			}
			if rule := rn.lastSpec.ProxyConfig.Injection[i].Rule; rule.Host != hostB || rule.SecretName != "deploy-token" {
				t.Errorf("the placeholder fills %s from %s, want %s from deploy-token: the grant that delivered the value", rule.Host, rule.SecretName, hostB)
			}
			if len(rec.created) != 1 || !rec.created[0].Spec.OwnerOnly {
				t.Errorf("authored grants %+v, want only the delivering grant's, owner-only", rec.created)
			}
			for _, ev := range audit.snapshot() {
				if ev.Action != "run.secret_placeholder.resolve" {
					continue
				}
				var d map[string]any
				if err := json.Unmarshal(ev.Data, &d); err != nil || d["host"] != hostB || d["secret_name"] != "deploy-token" {
					t.Errorf("run.secret_placeholder.resolve data %s, want the delivering grant's host and secret", ev.Data)
				}
			}
		})
	}
}

// The sentence of each cause is the one the audit row has always carried: AUDIT-ACTIONS.md paraphrases it, and
// rows written before the cause existed keep it.
func TestPlaceholderCause_SentencesUnchanged(t *testing.T) {
	want := map[string]string{
		placeholderCauseMultiline:   "the value spans more than one line, so it cannot ride a request header",
		placeholderCauseNotAllowed:  "the host is not an exact entry of the run's allowlist",
		placeholderCauseHostTaken:   "the host already carries another credential",
		placeholderCauseUnrecorded:  "its injection grant could not be recorded",
		placeholderCauseRuleInvalid: "its injection rule did not decode",
	}
	if len(placeholderCauseSentence) != len(want) {
		t.Fatalf("%d causes, want %d", len(placeholderCauseSentence), len(want))
	}
	for cause, sentence := range want {
		if got := placeholderCauseSentence[cause]; got != sentence {
			t.Errorf("%s = %q, want %q", cause, got, sentence)
		}
	}
	for cause, token := range map[string]string{
		placeholderCauseMultiline: "value_multiline", placeholderCauseNotAllowed: "host_not_allowlisted",
		placeholderCauseHostTaken: "host_taken", placeholderCauseUnrecorded: "grant_unrecorded", placeholderCauseRuleInvalid: "rule_invalid",
	} {
		if cause != token {
			t.Errorf("cause %q, want the token %q", cause, token)
		}
	}
}

// A secret that went in as its value is recorded with its cause token beside the sentence.
func TestSecretPlaceholders_RowCarriesTheCause(t *testing.T) {
	for _, tc := range []struct {
		name, cause, sentence string
		value                 string
		allowed               string
		grants                func(*testing.T) []types.GrantSpec
	}{
		{"line break", placeholderCauseMultiline, placeholderCauseSentence[placeholderCauseMultiline], "two-line\nvalue-0001", placeholderHost,
			func(t *testing.T) []types.GrantSpec {
				return []types.GrantSpec{hostScoped(t, envSecretGrant("BREAK_TOKEN", "break-token"))}
			}},
		{"host not on the allowlist", placeholderCauseNotAllowed, placeholderCauseSentence[placeholderCauseNotAllowed], "one-line-value-0001", "other.corp.test",
			func(t *testing.T) []types.GrantSpec {
				return []types.GrantSpec{hostScoped(t, envSecretGrant("BREAK_TOKEN", "break-token"))}
			}},
		{"host already taken", placeholderCauseHostTaken, placeholderCauseSentence[placeholderCauseHostTaken], "one-line-value-0001", placeholderHost,
			func(t *testing.T) []types.GrantSpec {
				return []types.GrantSpec{hostScoped(t, envSecretGrant("FIRST_TOKEN", "break-token")), hostScoped(t, envSecretGrant("BREAK_TOKEN", "break-token"))}
			}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rn := &fakeRunner{}
			srv, st, audit, run := dispatchTeardownFixture(t, rn, types.RunPending)
			run.Task = ""
			st.run = run
			srv.cfg.Store, srv.cfg.MaskRegistry = &grantRecStore{dispatchTestStore: st}, secretmask.NewRegistry()
			srv.cfg.Secrets = &memSecrets{m: map[string][]byte{"break-token": []byte(tc.value)}}
			srv.cfg.EnvSecretPlaceholders = true
			dispatchOf(srv, run, types.RunPolicySpec{AllowedDomains: []string{tc.allowed}, EligibleGrants: tc.grants(t)})
			events := audit.snapshot()
			ev := findAudit(events, run.ID, "run.secret_placeholder.resolve", "failure")
			if ev == nil {
				t.Fatalf("no failure row; events: %s", auditDump(events, run.ID))
			}
			var d placeholderRowData
			if err := json.Unmarshal(ev.Data, &d); err != nil {
				t.Fatal(err)
			}
			if d.Cause != tc.cause || d.Reason != tc.sentence || d.Kind != string(types.GrantEnvSecret) || d.SecretName != "break-token" || d.Host != placeholderHost {
				t.Errorf("row %s, want cause %q and the sentence %q", ev.Data, tc.cause, tc.sentence)
			}
		})
	}
}
