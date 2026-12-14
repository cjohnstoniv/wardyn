// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package proxy

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/egress"
	"github.com/cjohnstoniv/wardyn/internal/headerfold"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

const secretHeaderValue = "gw-second-credential-0123456789"

// secretHeaderCP is a control plane that answers each grant in answers, and every other grant with a 403.
func secretHeaderCP(t *testing.T, answers map[uuid.UUID]types.ResolvedInjection) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gid, err := uuid.Parse(r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:])
		ri, ok := answers[gid]
		if err != nil || !ok || r.Header.Get("Authorization") != "Bearer tok" {
			http.Error(w, "the grant is withheld", http.StatusForbidden)
			return
		}
		_ = json.NewEncoder(w).Encode(ri)
	}))
	t.Cleanup(srv.Close)
	return srv
}

// secretHeaderInj is a static credential on the gateway host with the given secret headers.
func secretHeaderInj(cred injectedHeader, secrets ...*secretHeader) *injector {
	inj := staticInj(map[string]injectedHeader{portkeyGatewayHost: cred})
	inj.secretHeaders = map[string][]*secretHeader{portkeyGatewayHost: secrets}
	return inj
}

// staticSecret is a secret header whose value is already resolved and never re-resolves.
func staticSecret(name, value string) *secretHeader {
	return &secretHeader{name: name, entry: &injEntry{header: injectedHeader{name: name, value: value}}}
}

// sandboxSecretSpellings is a sandbox's own headers under the secret header's name, in two spellings.
func sandboxSecretSpellings() http.Header {
	h := http.Header{}
	h.Set("Content-Type", "application/json")
	h.Set("X-Upstream-Key", "SANDBOX-ONE")
	h["X_upstream_KEY"] = []string{"SANDBOX-TWO"}
	return h
}

// secretSpellings is every value h carries under a spelling of X-Upstream-Key.
func secretSpellings(h http.Header) []string {
	var out []string
	for k, vs := range h {
		if headerfold.Fold(k) == headerfold.Fold("X-Upstream-Key") {
			out = append(out, vs...)
		}
	}
	return out
}

func secretHeadersConfig(t *testing.T, injection, secret []map[string]any, plain map[string]map[string]string) error {
	t.Helper()
	extra := map[string]any{"llm_upstreams": map[string]string{anthropicHost: "https://" + portkeyGatewayHost + "/v1"}}
	if injection != nil {
		extra["injection"] = injection
	}
	if secret != nil {
		extra["llm_secret_headers"] = secret
	}
	if plain != nil {
		extra["llm_headers"] = plain
	}
	_, err := LoadConfigBytes(baseConfigJSON(t, extra))
	return err
}

func secretRule(header string, edit ...func(map[string]any)) map[string]any {
	m := map[string]any{"host": portkeyGatewayHost, "header": header, "secret_name": "wardyn-harness-provhdr-x-org-0-oauth",
		"format": "%s", "require_tls": true, "grant_id": uuid.NewString()}
	for _, e := range edit {
		e(m)
	}
	return m
}

func TestConfig_LLMSecretHeadersAreValidated(t *testing.T) {
	cred := []map[string]any{{"host": portkeyGatewayHost, "header": "Authorization", "secret_name": "k", "format": "Bearer %s",
		"require_tls": true, "grant_id": uuid.NewString()}}
	ownCred := []map[string]any{{"host": portkeyGatewayHost, "header": "X-Gateway-Pass", "secret_name": "k", "format": "%s",
		"require_tls": true, "grant_id": uuid.NewString()}}
	five := map[string]map[string]string{portkeyGatewayHost: {"X-A": "v", "X-B": "v", "X-C": "v", "X-D": "v", "X-E": "v"}}
	many := []map[string]any{secretRule("X-S1"), secretRule("X-S2"), secretRule("X-S3"), secretRule("X-S4")}
	for name, tc := range map[string]struct {
		injection []map[string]any
		secret    []map[string]any
		plain     map[string]map[string]string
		want      string // "" accepts
	}{
		"one header":                    {cred, []map[string]any{secretRule("X-Upstream-Key")}, nil, ""},
		"a credential-like name":        {cred, []map[string]any{secretRule("X-Upstream-Api-Key")}, nil, ""},
		"eight, plain and secret":       {cred, many[:3], five, ""},
		"not a gateway host":            {cred, []map[string]any{secretRule("X-K", func(m map[string]any) { m["host"] = "other.corp.test" })}, nil, "llm_upstreams"},
		"no require_tls":                {cred, []map[string]any{secretRule("X-K", func(m map[string]any) { m["require_tls"] = false })}, nil, "require_tls"},
		"no grant":                      {cred, []map[string]any{secretRule("X-K", func(m map[string]any) { delete(m, "grant_id") })}, nil, "grant_id"},
		"no credential rule":            {nil, []map[string]any{secretRule("X-K")}, nil, "carries no injection rule"},
		"a proxy-owned name":            {cred, []map[string]any{secretRule("X-Api-Key")}, nil, "the proxy owns"},
		"a proxy-owned name, respelled": {cred, []map[string]any{secretRule("x_api_KEY")}, nil, "the proxy owns"},
		"the credential's own header":   {ownCred, []map[string]any{secretRule("x_gateway-pass")}, nil, "own credential header"},
		"a Wardyn header":               {cred, []map[string]any{secretRule("X-Wardyn-Run")}, nil, "Wardyn header"},
		"a route override":              {cred, []map[string]any{secretRule("X-Forwarded-Host")}, nil, "reserved"},
		"twice, by punctuation":         {cred, []map[string]any{secretRule("X-Upstream-Key"), secretRule("x_upstream_key")}, nil, "listed twice"},
		"also a plain header":           {cred, []map[string]any{secretRule("X-Team")}, map[string]map[string]string{portkeyGatewayHost: {"x-team": "a"}}, "listed twice"},
		"nine, plain and secret":        {cred, many, five, "at most 8"},
		"another port than the credential": {cred, []map[string]any{secretRule("X-K", func(m map[string]any) {
			m["port"], m["path_prefixes"] = 443, []string{"/v1/"}
		})}, nil, "credential rule's own"},
		"a pinned rule": {cred, []map[string]any{secretRule("X-K", func(m map[string]any) { m["pin_path"] = "/v1/messages" })}, nil, "pin_path"},
	} {
		t.Run(name, func(t *testing.T) {
			err := secretHeadersConfig(t, tc.injection, tc.secret, tc.plain)
			switch {
			case tc.want == "" && err != nil:
				t.Fatalf("LoadConfigBytes = %v, want it accepted", err)
			case tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)):
				t.Fatalf("LoadConfigBytes = %v, want a refusal naming %q", err, tc.want)
			}
		})
	}
}

// Start resolves each secret header once: a refusal, an answer for another header, or a host outside the exact
// allowlist fails start; a good answer is held and masked.
func TestSecretHeaders_BootResolve(t *testing.T) {
	good, other, withheld := uuid.New(), uuid.New(), uuid.New()
	cp := secretHeaderCP(t, map[uuid.UUID]types.ResolvedInjection{
		good:  {Header: "X-Upstream-Key", Value: secretHeaderValue, JTI: "j1"},
		other: {Header: "X-Other", Value: secretHeaderValue, JTI: "j2"},
	})
	pol := CompilePolicy(types.RunPolicySpec{AllowedDomains: []string{portkeyGatewayHost}})
	rule := func(gid uuid.UUID, host string) []InjectionConfig {
		return []InjectionConfig{{GrantID: gid, InjectionRule: egress.InjectionRule{Host: host, Header: "X-Upstream-Key", Format: "%s", RequireTLS: true}}}
	}
	build := func(rules []InjectionConfig) (*injector, error) {
		inj := &injector{base: cp.URL, token: newTokenSource("tok"), client: cp.Client(), maskKey: uuid.New()}
		t.Cleanup(func() { procRegistry.Evict(inj.maskKey) })
		return inj, inj.buildSecretHeaders(context.Background(), pol, rules)
	}
	for name, rules := range map[string][]InjectionConfig{
		"withheld":          rule(withheld, portkeyGatewayHost),
		"another header":    rule(other, portkeyGatewayHost),
		"not in allowlist":  rule(good, "other.corp.test"),
		"alias not allowed": {{GrantID: good, InjectionRule: egress.InjectionRule{Host: portkeyGatewayHost, Header: "X-Upstream-Key", RequireTLS: true, AliasHosts: []string{"alias.corp.test"}, Port: 443}}},
	} {
		if _, err := build(rules); err == nil || strings.Contains(err.Error(), secretHeaderValue) {
			t.Errorf("%s: buildSecretHeaders = %v, want a refusal that does not carry the value", name, err)
		}
	}
	inj, err := build(rule(good, "PortKey.Corp.Test"))
	if err != nil {
		t.Fatalf("buildSecretHeaders = %v", err)
	}
	if got := inj.secretHeadersFor(portkeyGatewayHost); len(got) != 1 || got[0].entry.header.value != secretHeaderValue || got[0].name != "X-Upstream-Key" {
		t.Fatalf("secret headers held = %+v, want the one resolved header", got)
	}
	line, _ := json.Marshal(map[string]string{"cause": "upstream said " + secretHeaderValue})
	if got := maskDecisionBytes(line); bytes.Contains(got, []byte(secretHeaderValue)) {
		t.Fatalf("a decision line carries the secret header's value: %s", got)
	}
}

// The sidecar refuses to start when a secret header's value cannot be resolved, even with its credential resolved.
func TestNewServer_FailsWhenASecretHeaderCannotResolve(t *testing.T) {
	credGrant, secretGrant := uuid.New(), uuid.New()
	cp := secretHeaderCP(t, map[uuid.UUID]types.ResolvedInjection{credGrant: {Header: "Authorization", Value: "Bearer BROKERED"}})
	raw := baseConfigJSON(t, map[string]any{
		"listen": "127.0.0.1:0", "control_plane_url": cp.URL,
		"policy":        types.RunPolicySpec{AllowedDomains: []string{portkeyGatewayHost}},
		"llm_upstreams": map[string]string{anthropicHost: "https://" + portkeyGatewayHost + "/v1"},
		"injection": []InjectionConfig{{GrantID: credGrant, InjectionRule: egress.InjectionRule{Host: portkeyGatewayHost,
			Header: "Authorization", SecretName: "k", Format: "Bearer %s", RequireTLS: true}}},
		"llm_secret_headers": []InjectionConfig{{GrantID: secretGrant, InjectionRule: egress.InjectionRule{Host: portkeyGatewayHost,
			Header: "X-Upstream-Key", SecretName: "s", Format: "%s", RequireTLS: true}}},
	})
	cfg, err := LoadConfigBytes(raw)
	if err != nil {
		t.Fatalf("LoadConfigBytes: %v", err)
	}
	srv, err := newServer(context.Background(), cfg, &http.Client{Timeout: 5 * time.Second}, &bytes.Buffer{}, serverHooks{res: publicResolver{}})
	if err == nil {
		_ = srv.Shutdown(context.Background())
		t.Fatal("newServer started with a secret header it could not resolve")
	}
	if !strings.Contains(err.Error(), "X-Upstream-Key") {
		t.Fatalf("newServer = %v, want the refusal to name the header", err)
	}
}

// On every lane the value arrives once, under the configured name, beside the brokered credential and the plain
// extras, and no sandbox spelling of the name reaches the gateway.
func TestSecretHeaders_ArriveOnEveryLane(t *testing.T) {
	for _, lane := range portkeyLanes {
		t.Run(lane.name, func(t *testing.T) {
			up := captureUpstream(t, true, `{"ok":true}`)
			inj := secretHeaderInj(injectedHeader{name: "Authorization", value: "Bearer BROKERED"}, staticSecret("X-Upstream-Key", secretHeaderValue))
			p := extraHeaderProxy(up, portkeyGatewayHost, true, inj, map[string]map[string]string{portkeyGatewayHost: {"X-Team": "platform"}})
			rec := lane.send(t, p, portkeyGatewayHost, sandboxSecretSpellings())
			if rec.Code != http.StatusOK || !up.reached {
				t.Fatalf("status = %d reached = %v body = %q", rec.Code, up.reached, rec.Body.String())
			}
			if got := secretSpellings(up.header); len(got) != 1 || got[0] != secretHeaderValue || up.header.Get("X-Upstream-Key") != secretHeaderValue {
				t.Errorf("gateway saw %q under the secret header's name, want the configured value alone", got)
			}
			if up.header.Get("Authorization") != "Bearer BROKERED" || up.header.Get("X-Team") != "platform" {
				t.Errorf("Authorization = %q, X-Team = %q, want the credential and the plain extra kept", up.header.Get("Authorization"), up.header.Get("X-Team"))
			}
			for _, d := range sinkLogs(p) {
				if b, _ := json.Marshal(d); bytes.Contains(maskDecisionBytes(b), []byte(secretHeaderValue)) {
					t.Errorf("a decision row carries the value: %s", b)
				}
			}
		})
	}
}

// A secret header never replaces the credential's own header. Beside it, the credential arrives as brokered and the
// secret header with it; one whose name is, ignoring punctuation and case, the header the credential was answered
// under refuses the call, so neither goes without the credential nor stands in for it.
func TestSecretHeaders_NeverReplaceTheCredentialHeader(t *testing.T) {
	for _, lane := range portkeyLanes {
		t.Run(lane.name+"/beside", func(t *testing.T) {
			up := captureUpstream(t, true, `{"ok":true}`)
			inj := secretHeaderInj(injectedHeader{name: "X-Gateway-Pass", value: "BROKERED"}, staticSecret("X-Other-Key", secretHeaderValue))
			p := extraHeaderProxy(up, portkeyGatewayHost, true, inj, nil)
			h := http.Header{"Content-Type": {"application/json"}, "X_gateway-pass": {"SANDBOX-PASS"}}
			rec := lane.send(t, p, portkeyGatewayHost, h)
			if rec.Code != http.StatusOK || !up.reached {
				t.Fatalf("status = %d reached = %v", rec.Code, up.reached)
			}
			var pass []string
			for k, vs := range up.header {
				if headerfold.Fold(k) == headerfold.Fold("X-Gateway-Pass") {
					pass = append(pass, vs...)
				}
			}
			if len(pass) != 1 || pass[0] != "BROKERED" || up.header.Get("X-Other-Key") != secretHeaderValue {
				t.Errorf("X-Gateway-Pass = %q, X-Other-Key = %q, want the brokered credential alone and the secret header", pass, up.header.Get("X-Other-Key"))
			}
		})
		t.Run(lane.name+"/same name", func(t *testing.T) {
			up := captureUpstream(t, true, `{"ok":true}`)
			inj := secretHeaderInj(injectedHeader{name: "X-Gateway-Pass", value: "BROKERED"},
				staticSecret("x_gateway-PASS", secretHeaderValue), staticSecret("X-Other-Key", "other-secret-value-0123"))
			p := extraHeaderProxy(up, portkeyGatewayHost, true, inj, nil)
			rec := lane.send(t, p, portkeyGatewayHost, http.Header{"Content-Type": {"application/json"}})
			if up.reached || rec.Code != http.StatusBadGateway {
				t.Fatalf("status = %d reached = %v (X-Gateway-Pass %q, X-Other-Key %q), want the call refused and nothing sent",
					rec.Code, up.reached, up.header.Values("X-Gateway-Pass"), up.header.Values("X-Other-Key"))
			}
		})
	}
}

// A request the credential is not attached to (here: its rule is pinned to another request) gets no secret header,
// though the secret header's own rule would admit it, and the sandbox's spellings of its name are still removed.
func TestSecretHeaders_OnlyWithTheCredential(t *testing.T) {
	for _, lane := range portkeyLanes {
		t.Run(lane.name, func(t *testing.T) {
			up := captureUpstream(t, true, `{"ok":true}`)
			inj := secretHeaderInj(injectedHeader{name: "Authorization", value: "Bearer BROKERED"}, staticSecret("X-Upstream-Key", secretHeaderValue))
			inj.byHost[portkeyGatewayHost].rule = egress.InjectionRule{Host: portkeyGatewayHost, PinPath: "/v1/models"}
			p := extraHeaderProxy(up, portkeyGatewayHost, true, inj, nil)
			lane.send(t, p, portkeyGatewayHost, sandboxSecretSpellings())
			if !up.reached {
				t.Fatal("the request did not reach the gateway")
			}
			if got := secretSpellings(up.header); len(got) != 0 || up.header.Get("Authorization") != "" {
				t.Errorf("gateway saw %q under the secret header's name and Authorization %q, want neither", got, up.header.Get("Authorization"))
			}
		})
	}
}

// The value goes only to the gateway's own leg: another port, another scheme or a path outside the rule's prefixes
// gets nothing, and the sandbox's spellings are removed on each. The plain lane removes them even where it attaches
// no credential at all (cleartext to the gateway).
func TestSecretHeaders_OnlyOnTheGatewayLeg(t *testing.T) {
	up := captureUpstream(t, true, `{"ok":true}`)
	secret := staticSecret("X-Upstream-Key", secretHeaderValue)
	inj := secretHeaderInj(injectedHeader{name: "Authorization", value: "Bearer BROKERED"}, secret)
	p := extraHeaderProxy(up, portkeyGatewayHost, true, inj, nil)
	for name, tc := range map[string]struct {
		port int
		tls  bool
		path string
		want bool
	}{
		"the gateway's leg": {443, true, "/v1/messages", true},
		"another port":      {8443, true, "/v1/messages", false},
		"cleartext":         {443, false, "/v1/messages", false},
	} {
		h := sandboxSecretSpellings()
		p.stripSecretHeaderNames(h, portkeyGatewayHost) // as every lane does, before the credential
		set, err := p.applySecretHeaders(context.Background(), h, portkeyGatewayHost, tc.port, tc.tls, tc.path, true, "Authorization")
		got := secretSpellings(h)
		if err != nil || set != tc.want || (tc.want && (len(got) != 1 || got[0] != secretHeaderValue)) || (!tc.want && len(got) != 0) {
			t.Errorf("%s: set %v err %v, headers %q", name, set, err, got)
		}
	}
	secret.entry.rule = egress.InjectionRule{Host: portkeyGatewayHost, RequireTLS: true, Port: 443, PathPrefixes: []string{"/inference/"}}
	h := sandboxSecretSpellings()
	p.stripSecretHeaderNames(h, portkeyGatewayHost)
	if set, err := p.applySecretHeaders(context.Background(), h, portkeyGatewayHost, 443, true, "/v1/messages", true, "Authorization"); set || err != nil || len(secretSpellings(h)) != 0 {
		t.Errorf("a path outside the prefixes: set %v err %v, headers %q", set, err, secretSpellings(h))
	}
	req := mustAbsReq(t, http.MethodPost, "http://"+portkeyGatewayHost+"/v1/messages", `{}`)
	req.Header = sandboxSecretSpellings()
	if _, err := p.applyInjection(req, portkeyGatewayHost, 80); err != nil || len(secretSpellings(req.Header)) != 0 {
		t.Errorf("plain lane in cleartext: err %v, headers %q, want the sandbox's spellings removed", err, secretSpellings(req.Header))
	}
}

// A value that cannot be resolved refuses the call on every lane: nothing reaches the gateway, the answer is the
// credential_unavailable refusal, and the deny row names the header.
func TestSecretHeaders_ResolveErrorRefusesTheCall(t *testing.T) {
	for _, lane := range portkeyLanes {
		t.Run(lane.name, func(t *testing.T) {
			cp := secretHeaderCP(t, nil)
			up := captureUpstream(t, true, `{"ok":true}`)
			secret := &secretHeader{name: "X-Upstream-Key", entry: &injEntry{grantID: uuid.New()}}
			inj := secretHeaderInj(injectedHeader{name: "Authorization", value: "Bearer BROKERED"}, secret)
			inj.base, inj.token, inj.client = cp.URL, newTokenSource("tok"), cp.Client()
			p := extraHeaderProxy(up, portkeyGatewayHost, true, inj, nil)
			rec := lane.send(t, p, portkeyGatewayHost, sandboxSecretSpellings())
			if up.reached || rec.Code != http.StatusBadGateway {
				t.Fatalf("status = %d reached = %v, want a 502 and nothing sent", rec.Code, up.reached)
			}
			named := false
			for _, d := range sinkLogs(p) {
				if d.Decision == egress.Deny && strings.Contains(d.Cause, "X-Upstream-Key header") {
					named = true
				}
			}
			if !named {
				t.Error("no deny row names the header")
			}
		})
	}
}

// A secret header re-resolves before its lease ends, and the new value is masked before it is sent.
func TestSecretHeaders_RefreshBeforeTheLeaseEnds(t *testing.T) {
	gid := uuid.New()
	const fresh = "gw-second-credential-rotated-987654"
	cp := secretHeaderCP(t, map[uuid.UUID]types.ResolvedInjection{gid: {Header: "X-Upstream-Key", Value: fresh, JTI: "j2",
		ExpiresAt: time.Now().Add(15 * time.Minute).UnixMilli()}})
	secret := &secretHeader{name: "X-Upstream-Key", entry: &injEntry{grantID: gid,
		header: injectedHeader{name: "X-Upstream-Key", value: secretHeaderValue}, expiresAt: time.Now().Add(time.Minute).UnixMilli()}}
	inj := secretHeaderInj(injectedHeader{name: "Authorization", value: "Bearer BROKERED"}, secret)
	inj.base, inj.token, inj.client, inj.maskKey = cp.URL, newTokenSource("tok"), cp.Client(), uuid.New()
	t.Cleanup(func() { procRegistry.Evict(inj.maskKey) })
	p := extraHeaderProxy(captureUpstream(t, true, ""), portkeyGatewayHost, true, inj, nil)
	h := http.Header{}
	if _, err := p.applySecretHeaders(context.Background(), h, portkeyGatewayHost, 443, true, "/v1/messages", true, "Authorization"); err != nil {
		t.Fatal(err)
	}
	if got := h.Get("X-Upstream-Key"); got != fresh {
		t.Fatalf("X-Upstream-Key = %q, want the re-resolved value", got)
	}
	if got := maskDecisionBytes([]byte(`{"cause":"` + fresh + `"}`)); bytes.Contains(got, []byte(fresh)) {
		t.Fatalf("the re-resolved value is not masked: %s", got)
	}
}

// A secret header never goes out in cleartext: the proxy refuses a config whose gateway has an http:// upstream or a
// plaintext origin, and a cleartext leg to the gateway gets no value even if a config got past that.
func TestSecretHeaders_NeverInCleartext(t *testing.T) {
	cred := []map[string]any{{"host": portkeyGatewayHost, "header": "Authorization", "secret_name": "k", "format": "Bearer %s", "grant_id": uuid.NewString()}}
	_, err := LoadConfigBytes(baseConfigJSON(t, map[string]any{
		"llm_upstreams": map[string]string{anthropicHost: "http://" + portkeyGatewayHost + ":8080/v1"},
		"injection":     cred, "llm_secret_headers": []map[string]any{secretRule("X-Upstream-Key")},
	}))
	if err == nil || !strings.Contains(err.Error(), "cleartext") {
		t.Errorf("an http:// upstream: LoadConfigBytes = %v, want a refusal", err)
	}
	// A plaintext origin (an http:// mitm_hosts entry, as a test sign-in fake is written) on any of the rule's names.
	c := &Config{LLMUpstreams: map[string]string{anthropicHost: "https://" + portkeyGatewayHost + "/v1"},
		MITMHosts: []string{"http://ALIAS.corp.test:443"}}
	if !c.cleartextLegTo([]string{portkeyGatewayHost, "alias.corp.test"}) || c.cleartextLegTo([]string{portkeyGatewayHost}) {
		t.Error("cleartextLegTo does not find exactly the plaintext origin")
	}

	up := captureUpstream(t, false, `{"ok":true}`)
	secret := staticSecret("X-Upstream-Key", secretHeaderValue)
	inj := secretHeaderInj(injectedHeader{name: "Authorization", value: "Bearer BROKERED"}, secret)
	p := newProxy(Options{
		RunID:        uuid.New(),
		Policy:       CompilePolicy(types.RunPolicySpec{AllowedDomains: []string{portkeyGatewayHost}}),
		Sink:         &decisionSink{out: &bytes.Buffer{}, ch: make(chan queuedDecision, 64)},
		Resolver:     fakeResolver{m: map[string][]net.IP{portkeyGatewayHost: ips("93.184.216.10")}},
		Dial:         redirectDial(upstreamAddr(up.srv)),
		Injector:     inj,
		LLMUpstreams: map[string]string{anthropicHost: "http://" + portkeyGatewayHost + ":8080/v1"},
		MITMHosts:    []string{"http://" + portkeyGatewayHost + ":8080"},
	})
	h := sandboxSecretSpellings()
	if set, err := p.applySecretHeaders(context.Background(), h, portkeyGatewayHost, 8080, false, "/v1/messages", true, "Authorization"); set || err != nil {
		t.Errorf("a cleartext leg: set %v err %v, want nothing set", set, err)
	}
	rec := httptest.NewRecorder()
	req := mustLocalReq(t, http.MethodPost, llmAnthropicPrefix+"messages", strings.NewReader(`{"hi":1}`))
	req.Header = sandboxSecretSpellings()
	p.ServeHTTP(rec, req)
	if !up.reached || len(secretSpellings(up.header)) != 0 {
		t.Errorf("brokered over cleartext: status %d reached %v, gateway saw %q under the secret header's name, want nothing", rec.Code, up.reached, secretSpellings(up.header))
	}
}

// The sandbox's trailers under a secret header's name never reach the gateway on the plain lane.
func TestSecretHeaders_TrailersStripped(t *testing.T) {
	var gotTrailer, gotHeader http.Header
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		gotTrailer, gotHeader = r.Trailer.Clone(), r.Header.Clone()
		_, _ = io.WriteString(w, `{"ok":true}`)
	}))
	t.Cleanup(srv.Close)
	inj := secretHeaderInj(injectedHeader{name: "Authorization", value: "Bearer BROKERED"}, staticSecret("X-Upstream-Key", secretHeaderValue))
	p := extraHeaderProxy(&capturedUpstream{srv: srv}, portkeyGatewayHost, true, inj, nil)
	rec := httptest.NewRecorder()
	req := mustAbsReq(t, http.MethodPost, "https://"+portkeyGatewayHost+"/v1/messages", `{"hi":1}`)
	req.ContentLength = -1
	req.TransferEncoding = []string{"chunked"}
	req.Trailer = http.Header{"X-Upstream-Key": {"SANDBOX-TRAILER"}, "X_upstream_key": {"SANDBOX-TRAILER-2"}}
	p.ServeHTTP(rec, req)
	if gotHeader == nil || gotHeader.Get("X-Upstream-Key") != secretHeaderValue {
		t.Fatalf("status %d: gateway header X-Upstream-Key = %q, want the configured value", rec.Code, gotHeader.Values("X-Upstream-Key"))
	}
	if len(secretSpellings(gotTrailer)) != 0 {
		t.Errorf("the gateway received sandbox trailers under the secret header's name: %v", gotTrailer)
	}
}

// Each difference between a secret header's rule and its gateway's credential rule, one at a time.
func TestConfig_LLMSecretHeaderScope(t *testing.T) {
	gid := uuid.NewString()
	cred := func(edit ...func(map[string]any)) []map[string]any {
		m := map[string]any{"host": portkeyGatewayHost, "header": "Authorization", "secret_name": "k", "format": "Bearer %s",
			"require_tls": true, "grant_id": gid, "port": 443, "path_prefixes": []string{"/v1"}}
		for _, e := range edit {
			e(m)
		}
		return []map[string]any{m}
	}
	scoped := func(m map[string]any) { m["port"], m["path_prefixes"] = 443, []string{"/v1"} }
	alias := func(a string) func(map[string]any) { return func(m map[string]any) { m["alias_hosts"] = []string{a} } }
	for name, tc := range map[string]struct {
		injection []map[string]any
		secret    map[string]any
		accept    bool
	}{
		"same scope":             {cred(), secretRule("X-K", scoped), true},
		"other prefixes":         {cred(), secretRule("X-K", func(m map[string]any) { m["port"], m["path_prefixes"] = 443, []string{"/v2"} }), false},
		"other port":             {cred(), secretRule("X-K", func(m map[string]any) { m["port"], m["path_prefixes"] = 8443, []string{"/v1"} }), false},
		"no scope":               {cred(), secretRule("X-K"), false},
		"extra prefix":           {cred(), secretRule("X-K", func(m map[string]any) { m["port"], m["path_prefixes"] = 443, []string{"/v1", "/v2"} }), false},
		"alias only on secret":   {cred(), secretRule("X-K", scoped, alias("alias.corp.test")), false},
		"alias only on cred":     {cred(alias("alias.corp.test")), secretRule("X-K", scoped), false},
		"other alias":            {cred(alias("alias.corp.test")), secretRule("X-K", scoped, alias("alias2.corp.test")), false},
		"same alias, other case": {cred(alias("alias.corp.test")), secretRule("X-K", scoped, alias("Alias.Corp.Test")), true},
		"secret placeholder":     {cred(), secretRule("X-K", scoped, func(m map[string]any) { m["placeholder"] = "PLACEHOLDER-0123456789" }), false},
		"cred placeholder":       {cred(func(m map[string]any) { m["placeholder"] = "PLACEHOLDER-0123456789" }), secretRule("X-K", scoped), false},
		"secret pin_query":       {cred(), secretRule("X-K", scoped, func(m map[string]any) { m["pin_query"] = map[string]string{"a": "b"} }), false},
		"secret pin_routes": {cred(), secretRule("X-K", scoped, func(m map[string]any) {
			m["pin_routes"] = []map[string]string{{"method": "POST", "path": "/v1/messages"}}
		}), false},
		"secret pin_path": {cred(), secretRule("X-K", scoped, func(m map[string]any) { m["pin_path"] = "/v1/messages" }), false},
		"cred pinned (routes)": {cred(func(m map[string]any) {
			m["pin_routes"] = []map[string]string{{"method": "POST", "path": "/v1/messages"}}
		}), secretRule("X-K", scoped), true},
		"another format":          {cred(), secretRule("X-K", scoped, func(m map[string]any) { m["format"] = "Bearer %s" }), true},
		"named X-Request-Id":      {cred(), secretRule("X-Request-Id", scoped), false},
		"named Request_Id":        {cred(), secretRule("Request_Id", scoped), false},
		"named X-Amzn-Request-Id": {cred(), secretRule("X-Amzn-Request-Id", scoped), false},
	} {
		if err := secretHeadersConfig(t, tc.injection, []map[string]any{tc.secret}, nil); (err == nil) != tc.accept {
			t.Errorf("%s: LoadConfigBytes = %v, want accepted %v", name, err, tc.accept)
		}
	}
}

// The save rule and the load rule are one predicate: a request id the gateway route removes is refused by the
// exported rule the control plane saves against, not only at load.
func TestReservedSecretHeader_RefusesRequestIDs(t *testing.T) {
	for _, name := range []string{"X-Request-Id", "x_request_id", "Request-Id", "X-Amzn-Request-Id"} {
		if err := ReservedSecretHeader(name); err == nil || !strings.Contains(err.Error(), "request id") {
			t.Errorf("ReservedSecretHeader(%q) = %v, want the request-id refusal", name, err)
		}
	}
	for _, name := range []string{"X-Upstream-Key", "X-Correlation-Id", "X-Client-Request-Id"} {
		if err := ReservedSecretHeader(name); err != nil {
			t.Errorf("ReservedSecretHeader(%q) = %v, want nil", name, err)
		}
	}
}

// An opaque CONNECT to a gateway host with secret headers is refused: inside it the proxy could neither remove the
// sandbox's spelling of their names nor set them. A host without secret headers is left to the other checks.
func TestSecretHeaders_OpaqueTunnelRefused(t *testing.T) {
	up := captureUpstream(t, true, `{"ok":true}`)
	inj := secretHeaderInj(injectedHeader{name: "Authorization", value: "Bearer BROKERED"}, staticSecret("X-Upstream-Key", secretHeaderValue))
	p := extraHeaderProxy(up, portkeyGatewayHost, true, inj, nil)
	rec := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodConnect, "http://"+portkeyGatewayHost+":443", nil)
	if !p.refuseOpaqueSecretHeaderTunnel(rec, r, portkeyGatewayHost, 443) || rec.Code != http.StatusForbidden {
		t.Fatalf("an opaque tunnel to the gateway was not refused: code %d", rec.Code)
	}
	if strings.Contains(rec.Body.String(), secretHeaderValue) {
		t.Error("the refusal carries the secret header's value")
	}
	rec = httptest.NewRecorder()
	if p.refuseOpaqueSecretHeaderTunnel(rec, r, "other.example.com", 443) {
		t.Error("a host with no secret headers was refused")
	}
}
