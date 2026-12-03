// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package proxy

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/cjohnstoniv/wardyn/internal/egress"
)

const namedGateway = "https://" + modelGateHost + ":443"

// namedGatewayProxy is providerGateProxy listing big-1, with the gateway's provider named "Corp gateway".
func namedGatewayProxy(t *testing.T) *Proxy {
	t.Helper()
	p, _, _ := providerGateProxy(t, []string{"big-1"}, nil)
	p.providerNames = compileProviderNames(map[string]string{namedGateway: "Corp gateway"})
	return p
}

func providerReq(t *testing.T) *http.Request {
	t.Helper()
	return withRouteShape(mustLocalReq(t, http.MethodPost, llmAnthropicPrefix+"messages", strings.NewReader(`{"model":"big-1"}`)), shapeAnthropic)
}

// Each refusal that labels a destination names the provider, never the gateway's address or the vendor.
func TestHostPortLabel_NamesTheProvider(t *testing.T) {
	deny := &egress.DecisionLog{Decision: egress.Deny, RuleSource: "builtin:default-deny"}
	for _, tc := range []struct {
		name   string
		reason string
		run    func(p *Proxy, w http.ResponseWriter, r *http.Request)
	}{
		{"model list refusal", reasonEgressDenied, func(p *Proxy, w http.ResponseWriter, r *http.Request) {
			p.refuseModelLimit(w, r, modelGateHost, 443, http.StatusForbidden, ruleSourceProviderModels, reasonEgressDenied, "not listed")
		}},
		{"local model refusal", reasonEgressDenied, func(p *Proxy, w http.ResponseWriter, r *http.Request) {
			p.refuseLocalModel(w, r, modelGateHost, 443, http.StatusForbidden, reasonEgressDenied, "not listed")
		}},
		{"no credential", reasonCredentialUnavailable, func(p *Proxy, w http.ResponseWriter, r *http.Request) {
			p.ServeHTTP(w, mustLocalReq(t, http.MethodPost, llmAnthropicPrefix+"messages", strings.NewReader(`{}`)))
		}},
		{"policy deny", reasonEgressDenied, func(p *Proxy, w http.ResponseWriter, r *http.Request) {
			p.writeEgressDenyLLM(w, shapeAnthropic, modelGateHost, 443, deny)
		}},
		{"protocol mismatch", reasonProtocolMismatch, func(p *Proxy, w http.ResponseWriter, r *http.Request) {
			p.writeUpstreamProtocolMismatch(w, shapeAnthropic, modelGateHost, 443, ruleSourceLLM, "mismatch", "cause", errors.New("raw"))
		}},
		{"upstream fault", "", func(p *Proxy, w http.ResponseWriter, r *http.Request) {
			p.writeBrokeredFault(w, shapeAnthropic, modelGateHost, brokeredFault{port: 443, ruleSource: ruleSourceLLM}, errors.New("dial tcp: connection refused"))
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := namedGatewayProxy(t)
			if tc.name == "no credential" {
				p.inject = nil // the route has no credential behind it
			}
			rec := httptest.NewRecorder()
			tc.run(p, rec, providerReq(t))
			msg := rec.Body.String()
			if !strings.Contains(msg, `model provider \"Corp gateway\" (`) && !strings.Contains(msg, `model provider "Corp gateway" (`) {
				t.Fatalf("answer = %q, want it to name model provider \"Corp gateway\"", msg)
			}
			for _, banned := range []string{modelGateHost, anthropicHost, openaiHost} {
				if strings.Contains(msg, banned) {
					t.Fatalf("answer = %q, must not contain %q", msg, banned)
				}
			}
			if got := rec.Header().Get(egressHeaderProvider); got != `name="Corp%20gateway"` {
				t.Fatalf("%s = %q", egressHeaderProvider, got)
			}
		})
	}
}

func TestProviderHeader_ClientVisible(t *testing.T) {
	// A provider-models refusal through the real handler.
	p, _, _ := providerGateProxy(t, []string{"big-1"}, nil)
	p.providerNames = compileProviderNames(map[string]string{namedGateway: "Corp gateway"})
	rec := callDep(t, p, http.MethodPost, llmAnthropicPrefix+"messages", `{"model":"other"}`)
	if rec.Code != http.StatusForbidden || rec.Header().Get(egressHeaderProvider) != `name="Corp%20gateway"` ||
		rec.Header().Get(egressHeaderWardynReason) != reasonEgressDenied || rec.Header().Get(egressHeaderHost) != "" {
		t.Fatalf("status %d headers %v", rec.Code, rec.Header())
	}
	if !strings.Contains(rec.Body.String(), `model provider \"Corp gateway\" (brokered:provider-models)`) {
		t.Fatalf("body = %q", rec.Body.String())
	}
	// A shaped policy deny: the provider's name, and X-Wardyn-Host stays the vendor front.
	deny := &egress.DecisionLog{Decision: egress.Deny, RuleSource: "builtin:default-deny"}
	rec = httptest.NewRecorder()
	p.writeEgressDenyLLM(rec, shapeAnthropic, modelGateHost, 443, deny)
	if rec.Header().Get(egressHeaderProvider) != `name="Corp%20gateway"` || rec.Header().Get(egressHeaderHost) != anthropicHost || rec.Header().Get(egressHeaderStatus) != egressRefusalDenied {
		t.Fatalf("shaped deny headers %v", rec.Header())
	}
	// A plain policy deny, and the opaque provider tunnel refusal.
	rec = httptest.NewRecorder()
	p.denyEgress(rec, modelGateHost, 443, deny, false, shapePlain)
	if rec.Header().Get(egressHeaderProvider) != `name="Corp%20gateway"` {
		t.Fatalf("plain deny headers %v", rec.Header())
	}
	rec = httptest.NewRecorder()
	if !p.refuseOpaqueProviderTunnel(rec, httptest.NewRequest(http.MethodConnect, "https://"+modelGateHost+":443", nil), modelGateHost, 443) ||
		rec.Header().Get(egressHeaderProvider) != `name="Corp%20gateway"` {
		t.Fatalf("opaque tunnel headers %v", rec.Header())
	}
	// With no name, no header and the answer is today's.
	q, _, _ := providerGateProxy(t, []string{"big-1"}, nil)
	rec = callDep(t, q, http.MethodPost, llmAnthropicPrefix+"messages", `{"model":"other"}`)
	if got := rec.Header().Get(egressHeaderProvider); got != "" || !strings.Contains(rec.Body.String(), "the configured model gateway") {
		t.Fatalf("unnamed: header %q body %q", got, rec.Body.String())
	}
}

func TestProviderHeader_Serialisation(t *testing.T) {
	p := namedGatewayProxy(t)
	p.providerNames = compileProviderNames(map[string]string{namedGateway: `Ünïcode "q"`})
	rec := httptest.NewRecorder()
	p.setProviderHeader(rec, modelGateHost, 443)
	got := rec.Header().Get(egressHeaderProvider)
	if got != `name="%C3%9Cn%C3%AFcode%20%22q%22"` {
		t.Fatalf("header = %q", got)
	}
	for _, c := range []byte(got) {
		if c < 0x20 || c > 0x7e {
			t.Fatalf("header byte %#x is not printable ASCII in %q", c, got)
		}
	}
}

func TestProviderHeader_Redacted(t *testing.T) {
	p := namedGatewayProxy(t)
	p.topologyRe = topologyPatterns("https://wardyn.corp.example", nil)
	p.providerNames = compileProviderNames(map[string]string{namedGateway: "wardyn.corp.example gateway"})
	rec := httptest.NewRecorder()
	p.setProviderHeader(rec, modelGateHost, 443)
	if got := rec.Header().Get(egressHeaderProvider); !strings.Contains(got, "%3Credacted%3E") || strings.Contains(got, "wardyn.corp.example") {
		t.Fatalf("header = %q, want the control plane's host redacted", got)
	}
	if got := p.hostPortLabel(shapeAnthropic, modelGateHost, 443); !strings.Contains(got, "<redacted>") || strings.Contains(got, "wardyn.corp.example") {
		t.Fatalf("label = %q", got)
	}
}

// A configured gateway with no provider name is "the configured model gateway": the vendor host of the route the
// call came in on is a host the request never reached, and the gateway's own address stays hidden.
func TestHostPortLabel_UnnamedGatewayNamesNoVendor(t *testing.T) {
	p, _, _ := modelGateProxy(t, nil)
	for _, shape := range []errShape{shapeAnthropic, shapeOpenAI} {
		got := p.hostPortLabel(shape, modelGateHost, 443)
		if got != "the configured model gateway" || strings.Contains(got, anthropicHost) || strings.Contains(got, openaiHost) || strings.Contains(got, modelGateHost) {
			t.Fatalf("label = %q", got)
		}
	}
	// A named provider still wins over the fallback.
	p.providerNames = compileProviderNames(map[string]string{namedGateway: "Corp gateway"})
	if got := p.hostPortLabel(shapeAnthropic, modelGateHost, 443); got != `model provider "Corp gateway"` {
		t.Fatalf("named label = %q", got)
	}
}
