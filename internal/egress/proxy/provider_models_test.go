// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package proxy

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/egress"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// providerGateProxy is modelGateProxy with the gateway's provider listing listed, and the run's own
// allowed_models list set to allowed (nil is off).
func providerGateProxy(t *testing.T, listed, allowed []string) (*Proxy, *capturedUpstream, *bytes.Buffer) {
	t.Helper()
	p, up, buf := modelGateProxy(t, allowed)
	if listed != nil {
		p.providerModels = compileProviderModels(map[string][]string{"https://" + modelGateHost + "/v1": listed})
	}
	return p, up, buf
}

func TestProviderModels_BrokeredRoutes(t *testing.T) {
	listed := []string{"big-1", "small-1", "gpt-5"}
	for _, tc := range []struct {
		name, route, body string
		status            int
		cause             string // "" == forwarded
	}{
		{"anthropic listed", llmAnthropicPrefix + "messages", `{"model":"big-1","max_tokens":4,"messages":[]}`, 200, ""},
		{"small model alias listed", llmAnthropicPrefix + "messages", `{"model":"small-1","messages":[]}`, 200, ""},
		{"count_tokens listed", llmAnthropicPrefix + "messages/count_tokens", `{"model":"big-1","messages":[]}`, 200, ""},
		{"openai chat listed", llmOpenAIPrefix + "chat/completions", `{"model":"gpt-5"}`, 200, ""},
		{"openai responses listed", llmOpenAIPrefix + "responses", `{"model":"gpt-5","input":"x"}`, 200, ""},
		{"anthropic not listed", llmAnthropicPrefix + "messages", `{"model":"gpt-4o"}`, 403, `model "gpt-4o" is not one of the models this run's model provider lists`},
		{"openai not listed", llmOpenAIPrefix + "responses", `{"model":"o3"}`, 403, `"o3" is not one of the models`},
		{"case sensitive", llmAnthropicPrefix + "messages", `{"model":"Big-1"}`, 403, "is not one of the models"},
		{"absent model", llmAnthropicPrefix + "messages", `{"messages":[]}`, 400, "the request's model could not be read"},
		{"null model", llmAnthropicPrefix + "messages", `{"model":null}`, 400, "the request's model could not be read"},
		{"batch", llmAnthropicPrefix + "messages/batches", `{"requests":[]}`, 403, "batch requests cannot be checked"},
		{"upload with no model", llmOpenAIPrefix + "files", `{}`, 403, "batch requests cannot be checked"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, up, buf := providerGateProxy(t, listed, nil)
			rec := httptest.NewRecorder()
			p.ServeHTTP(rec, mustLocalReq(t, http.MethodPost, tc.route, strings.NewReader(tc.body)))
			if rec.Code != tc.status {
				t.Fatalf("status = %d, want %d (body %q)", rec.Code, tc.status, rec.Body.String())
			}
			if tc.cause == "" {
				if !up.reached || up.body != tc.body {
					t.Fatalf("a listed model must be forwarded byte for byte: reached=%v body=%q", up.reached, up.body)
				}
				return
			}
			if up.reached {
				t.Fatal("a refused request must never reach the upstream")
			}
			d := lastDecision(t, buf)
			if d.Decision != egress.Deny || d.RuleSource != ruleSourceProviderModels || !strings.Contains(d.Cause, tc.cause) {
				t.Fatalf("decision = %+v, want a %s deny with cause containing %q", d, ruleSourceProviderModels, tc.cause)
			}
			if !strings.Contains(rec.Body.String(), ruleSourceProviderModels) || rec.Header().Get(egressHeaderWardynReason) == "" {
				t.Fatalf("the answer must name the rule source and a reason: %q", rec.Body.String())
			}
		})
	}
}

// A read is not a model call: it passes with the list set, as under allowed_models.
func TestProviderModels_ReadsPass(t *testing.T) {
	p, up, _ := providerGateProxy(t, []string{"big-1"}, nil)
	rec := httptest.NewRecorder()
	p.ServeHTTP(rec, mustLocalReq(t, http.MethodGet, llmAnthropicPrefix+"models", nil))
	if rec.Code != http.StatusOK || !up.reached {
		t.Fatalf("a read: status = %d reached = %v", rec.Code, up.reached)
	}
}

// With no list for the address, the gate reads nothing and the request is forwarded as before.
func TestProviderModels_OffForwardsAnyModel(t *testing.T) {
	p, up, _ := providerGateProxy(t, nil, nil)
	body := `{"model":"anything-at-all","messages":[]}`
	rec := httptest.NewRecorder()
	p.ServeHTTP(rec, mustLocalReq(t, http.MethodPost, llmAnthropicPrefix+"messages", strings.NewReader(body)))
	if rec.Code != http.StatusOK || !up.reached || up.body != body {
		t.Fatalf("no list: status = %d reached = %v body %q", rec.Code, up.reached, up.body)
	}
	// A list for another address does not touch this one.
	p, up, _ = modelGateProxy(t, nil)
	p.providerModels = compileProviderModels(map[string][]string{"https://other-gw.corp.internal": {"big-1"}})
	rec = httptest.NewRecorder()
	p.ServeHTTP(rec, mustLocalReq(t, http.MethodPost, llmAnthropicPrefix+"messages", strings.NewReader(`{"model":"x"}`)))
	if rec.Code != http.StatusOK || !up.reached {
		t.Fatalf("another address's list: status = %d reached = %v", rec.Code, up.reached)
	}
}

// Both lists hold: a model the run's allowed_models list refuses is refused by that gate first, and one
// it lists but the provider does not is refused by this one.
func TestProviderModels_AfterAllowedModels(t *testing.T) {
	for _, tc := range []struct {
		model, source string
		status        int
	}{
		{"big-1", "", 200},
		{"small-1", ruleSourceAllowedModels, 403},
		{"gpt-5", ruleSourceProviderModels, 403},
	} {
		p, up, buf := providerGateProxy(t, []string{"big-1", "small-1"}, []string{"big-1", "gpt-5"})
		rec := httptest.NewRecorder()
		p.ServeHTTP(rec, mustLocalReq(t, http.MethodPost, llmAnthropicPrefix+"messages", strings.NewReader(`{"model":"`+tc.model+`"}`)))
		if rec.Code != tc.status {
			t.Fatalf("%s: status = %d, want %d", tc.model, rec.Code, tc.status)
		}
		if tc.source == "" {
			if !up.reached {
				t.Fatalf("%s: not forwarded", tc.model)
			}
			continue
		}
		if d := lastDecision(t, buf); d.RuleSource != tc.source || up.reached {
			t.Fatalf("%s: decision = %+v reached = %v, want a %s refusal", tc.model, d, up.reached, tc.source)
		}
	}
}

// The body limit is the one the allowed_models gate has: an over-cap body is refused unread, never buffered past it.
func TestProviderModels_OverCapBodyRefused(t *testing.T) {
	old := maxLLMScanBody
	maxLLMScanBody = 64
	t.Cleanup(func() { maxLLMScanBody = old })
	p, up, buf := providerGateProxy(t, []string{"big-1"}, nil)
	body := `{"model":"big-1","messages":["` + strings.Repeat("x", 200) + `"]}`
	rec := httptest.NewRecorder()
	p.ServeHTTP(rec, mustLocalReq(t, http.MethodPost, llmAnthropicPrefix+"messages", strings.NewReader(body)))
	if rec.Code != http.StatusBadRequest || up.reached {
		t.Fatalf("an over-cap body: status = %d reached = %v", rec.Code, up.reached)
	}
	if d := lastDecision(t, buf); d.RuleSource != ruleSourceProviderModels {
		t.Fatalf("decision = %+v", d)
	}
}

// A CONNECT to a listed provider's address that would be an opaque tunnel is refused; another model
// host is not, with no run list.
func TestProviderModels_OpaqueTunnelRefused(t *testing.T) {
	newP := func(buf *bytes.Buffer) *Proxy {
		p := newProxy(Options{
			RunID:        uuid.New(),
			Policy:       CompilePolicy(types.RunPolicySpec{AllowedDomains: []string{"llm-gateway.corp.internal", anthropicHost}}),
			Sink:         &decisionSink{out: buf, ch: make(chan queuedDecision, 64)},
			Resolver:     publicResolver{},
			LLMUpstreams: map[string]string{anthropicHost: "https://llm-gateway.corp.internal/v1"},
		})
		p.providerModels = compileProviderModels(map[string][]string{"https://llm-gateway.corp.internal/v1": {"big-1"}})
		return p
	}
	buf := &bytes.Buffer{}
	rec := httptest.NewRecorder()
	newP(buf).handleConnect(rec, httptest.NewRequest(http.MethodConnect, "llm-gateway.corp.internal:443", nil))
	if rec.Code != http.StatusForbidden || rec.Header().Get(egressHeaderReason) != ruleSourceProviderModels {
		t.Fatalf("status = %d reason = %q body = %q, want the tunnel refused", rec.Code, rec.Header().Get(egressHeaderReason), rec.Body.String())
	}
	if d := lastDecision(t, buf); d.Decision != egress.Deny || d.RuleSource != ruleSourceProviderModels {
		t.Fatalf("decision = %+v", d)
	}
	rec = httptest.NewRecorder()
	newP(&bytes.Buffer{}).handleConnect(rec, httptest.NewRequest(http.MethodConnect, anthropicHost+":443", nil))
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("another model host: status = %d body = %q, want it left alone", rec.Code, rec.Body.String())
	}
}

func TestProviderModels_ConfigValidation(t *testing.T) {
	for _, tc := range []struct {
		name string
		m    map[string][]string
		want string // "" == valid
	}{
		{"unset", nil, ""},
		{"ok", map[string][]string{"https://gw.corp.example/inference": {"a", "b"}}, ""},
		{"vendor host", map[string][]string{"https://api.anthropic.com": {"a"}}, ""},
		{"not a url", map[string][]string{"gw.corp.example": {"a"}}, "want an http:// or https:// address"},
		{"empty list", map[string][]string{"https://gw.corp.example": {}}, "must list at least one model"},
		{"duplicate", map[string][]string{"https://gw.corp.example": {"a", "a"}}, `"a" is listed twice`},
		{"padded", map[string][]string{"https://gw.corp.example": {" a"}}, "leading or trailing space"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := (&Config{ProviderModels: tc.m}).validateProviderModels()
			if (tc.want == "") != (err == nil) || (err != nil && !strings.Contains(err.Error(), tc.want)) {
				t.Fatalf("err = %v, want %q", err, tc.want)
			}
		})
	}
}

// The key loads and round-trips, and an unset map is not written back (an older proxy refuses a key it
// does not know).
func TestProviderModels_ConfigLoads(t *testing.T) {
	base := map[string]any{
		"run_id": uuid.New().String(), "control_plane_url": "https://wardynd:8443", "control_plane_ca_pem": testCPCAPEM, "run_token": "tok",
	}
	raw, _ := json.Marshal(base)
	c, err := LoadConfigBytes(raw)
	if err != nil || c.ProviderModels != nil {
		t.Fatalf("unset: %+v %v", c, err)
	}
	if out, _ := json.Marshal(c); strings.Contains(string(out), "provider_models") {
		t.Fatalf("an unset map must not be written back: %s", out)
	}
	base["llm_upstreams"] = map[string]string{anthropicHost: "https://gw.corp.example/inference"}
	base["provider_models"] = map[string][]string{"https://gw.corp.example/inference": {"big-1"}}
	raw, _ = json.Marshal(base)
	if c, err = LoadConfigBytes(raw); err != nil || len(c.ProviderModels["https://gw.corp.example/inference"]) != 1 {
		t.Fatalf("provider_models did not load: %+v %v", c, err)
	}
}

// A listed model with a rerouting key in the body is refused under the provider's list, not under an
// allowed_models list the run does not have.
func TestProviderModels_RerouteKeyRefusalNamesTheProviderList(t *testing.T) {
	p, up, buf := providerGateProxy(t, []string{"big-1"}, nil)
	rec := httptest.NewRecorder()
	p.ServeHTTP(rec, mustLocalReq(t, http.MethodPost, llmAnthropicPrefix+"messages", strings.NewReader(`{"model":"big-1","models":["zz"],"messages":[]}`)))
	if rec.Code != http.StatusForbidden || up.reached {
		t.Fatalf("status = %d reached = %v, want the rerouting body refused", rec.Code, up.reached)
	}
	d := lastDecision(t, buf)
	if d.RuleSource != ruleSourceProviderModels || !strings.Contains(d.Cause, "off this run's model provider's models list") {
		t.Fatalf("decision = %+v, want a %s row naming the provider's list", d, ruleSourceProviderModels)
	}
}
