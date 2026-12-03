// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package proxy

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/types"
)

// The provider's list holds on every lane that forwards a model call, not only the brokered route and the
// plain lane: the terminated tunnel, the terminated via_org route and the plain via_org request.

// providerPathCases is each lane's three cases with only the provider's list set, and the two that show
// both lists intersect: a model the provider lists but allowed_models does not, and the reverse.
var providerPathCases = []struct {
	name, body string
	allowed    []string
	refusedBy  string // "" == let through
	status     int
}{
	{"off the list", `{"model":"other-1","messages":[]}`, nil, ruleSourceProviderModels, http.StatusForbidden},
	{"absent model", `{"messages":[]}`, nil, ruleSourceProviderModels, http.StatusBadRequest},
	{"listed", `{"model":"big-1","messages":[]}`, nil, "", 0},
	{"listed, not allowed", `{"model":"small-1","messages":[]}`, []string{"big-1", "other-1"}, ruleSourceAllowedModels, http.StatusForbidden},
	{"allowed, not listed", `{"model":"other-1","messages":[]}`, []string{"big-1", "other-1"}, ruleSourceProviderModels, http.StatusForbidden},
	{"in both", `{"model":"big-1","messages":[]}`, []string{"big-1", "other-1"}, "", 0},
}

// withProviderList sets the vendor host's provider list (big-1 and small-1) and the run's allowed_models.
func withProviderList(p *Proxy, allowed []string) {
	p.providerModels = compileProviderModels(map[string][]string{"https://" + anthropicHost: {"big-1", "small-1"}})
	p.allowedModels = modelSet(allowed)
}

func checkProviderPath(t *testing.T, refusedBy string, status, gotStatus int, body string) {
	t.Helper()
	if refusedBy == "" {
		if strings.Contains(body, ruleSourceProviderModels) || strings.Contains(body, ruleSourceAllowedModels) {
			t.Fatalf("a model both lists hold was refused: %d %q", gotStatus, body)
		}
		return
	}
	if gotStatus != status || !strings.Contains(body, refusedBy) {
		t.Fatalf("status = %d body = %q, want %d from %s", gotStatus, body, status, refusedBy)
	}
}

func TestProviderModels_TerminatedTunnelGated(t *testing.T) {
	for _, tc := range providerPathCases {
		t.Run(tc.name, func(t *testing.T) {
			buf := &bytes.Buffer{}
			// A request let through is dialled, and the dial fails at once: no network here.
			p := newProxy(Options{RunID: uuid.New(), Policy: CompilePolicy(types.RunPolicySpec{}), Resolver: publicResolver{},
				Sink: &decisionSink{out: buf, ch: make(chan queuedDecision, 64)},
				Dial: func(context.Context, string, string) (net.Conn, error) {
					return nil, errors.New("no network in this test")
				}})
			withProviderList(p, tc.allowed)
			rec := httptest.NewRecorder()
			p.serveMITMRequest(rec, httptest.NewRequest(http.MethodPost, "https://"+anthropicHost+"/v1/messages", strings.NewReader(tc.body)), anthropicHost, 443)
			checkProviderPath(t, tc.refusedBy, tc.status, rec.Code, rec.Body.String())
			if tc.refusedBy != "" {
				if d := lastDecision(t, buf); d.RuleSource != tc.refusedBy {
					t.Fatalf("decision = %+v, want a %s row", d, tc.refusedBy)
				}
			}
		})
	}
}

func TestProviderModels_ViaOrgTerminatedGated(t *testing.T) {
	for _, tc := range providerPathCases {
		t.Run(tc.name, func(t *testing.T) {
			p := newProxy(Options{RunID: uuid.New(), Policy: CompilePolicy(types.RunPolicySpec{}),
				ViaOrgRoutes: []ViaOrgRoute{{GrantID: uuid.New(), Host: anthropicHost}}})
			withProviderList(p, tc.allowed)
			rec := httptest.NewRecorder()
			p.serveMITMRequest(rec, httptest.NewRequest(http.MethodPost, "https://"+anthropicHost+"/v1/messages", strings.NewReader(tc.body)), anthropicHost, 443)
			checkProviderPath(t, tc.refusedBy, tc.status, rec.Code, rec.Body.String())
			// A request let through reaches forwardViaOrg, which has no control plane here.
			if tc.refusedBy == "" && (rec.Code != http.StatusBadGateway || !strings.Contains(rec.Body.String(), "control plane url not configured")) {
				t.Fatalf("status = %d body = %q, want it handed to the organisation", rec.Code, rec.Body.String())
			}
		})
	}
}

// A plain http:// request on a via_org route is judged as one to port 443, the only port the
// organisation dials, so a list keyed by the https address holds it.
func TestProviderModels_PlainViaOrgGated(t *testing.T) {
	for _, tc := range providerPathCases {
		t.Run(tc.name, func(t *testing.T) {
			f := newLaptopFixture(t)
			f.p.viaOrgRoutes = append(f.p.viaOrgRoutes, ViaOrgRoute{GrantID: f.header, Host: anthropicHost})
			withProviderList(f.p, tc.allowed)
			req, _ := http.NewRequest(http.MethodPost, "http://"+anthropicHost+"/v1/messages", strings.NewReader(tc.body))
			resp := proxyDoHandler(t, f.p, req)
			body := readAll(t, resp)
			_ = f.p.sink.close(context.Background())
			if tc.refusedBy == "" {
				if resp.StatusCode != http.StatusOK || f.cpSeen != 1 {
					t.Fatalf("status = %d, organisation saw %d, want the request forwarded", resp.StatusCode, f.cpSeen)
				}
				return
			}
			checkProviderPath(t, tc.refusedBy, tc.status, resp.StatusCode, body)
			if f.cpSeen != 0 || !strings.Contains(f.sink.String(), tc.refusedBy) {
				t.Fatalf("organisation saw %d; rows %s, want none forwarded and a %s row", f.cpSeen, f.sink.String(), tc.refusedBy)
			}
		})
	}
}

// TestModelGateCallSites is the census: a forwarding lane calls modelGatesRefused, which runs the run's
// allowed_models gate and then the provider's list. allowedModelRefused alone, or the shared body under
// either list, is called nowhere else, so a new lane that calls the old gate alone fails here.
func TestModelGateCallSites(t *testing.T) {
	want := map[string]map[string]int{
		"allowedModelRefused": {"provider_models.go": 1},
		"modelLimitRefused":   {"allowed_models.go": 1, "provider_models.go": 1},
		// The model host's opaque branch, and openTunnel itself: every opaque tunnel passes the second.
		"refuseOpaqueProviderTunnel": {"proxy.go": 2},
	}
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]map[string]int{"allowedModelRefused": {}, "modelLimitRefused": {}, "refuseOpaqueProviderTunnel": {}}
	call := regexp.MustCompile(`\.(allowedModelRefused|modelLimitRefused|refuseOpaqueProviderTunnel)\(`)
	for _, f := range files {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		src, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		for _, m := range call.FindAllStringSubmatch(string(src), -1) {
			got[m[1]][f]++
		}
	}
	for fn, sites := range want {
		for f, n := range got[fn] {
			if sites[f] != n {
				t.Errorf("%s: %d call(s) of %s; a forwarding lane calls modelGatesRefused instead", f, n, fn)
			}
		}
		for f, n := range sites {
			if got[fn][f] != n {
				t.Errorf("%s: %d call(s) of %s, want %d", f, got[fn][f], fn, n)
			}
		}
	}
	// openTunnel refuses a listed address before it dials anything.
	src, err := os.ReadFile("proxy.go")
	if err != nil {
		t.Fatal(err)
	}
	body := string(src)[strings.Index(string(src), "func (p *Proxy) openTunnel("):]
	if first := strings.Index(body, "\n}\n"); !strings.Contains(body[:first], "p.refuseOpaqueProviderTunnel(w, r, host, port)") ||
		strings.Index(body, "refuseOpaqueProviderTunnel") > strings.Index(body, "takeTunnelSlot") {
		t.Error("openTunnel no longer refuses a provider's listed address before it takes a slot and dials")
	}
}

// The plain-HTTP forward lane holds the provider's list as the others do.
func TestProviderModels_PlainLane(t *testing.T) {
	spec := types.RunPolicySpec{AllowedDomains: []string{anthropicHost}}
	for _, tc := range []struct {
		name, body string
		status     int
	}{
		{"listed", `{"model":"big-1","messages":[]}`, http.StatusOK},
		{"off the list", `{"model":"other-1","messages":[]}`, http.StatusForbidden},
		{"absent model", `{"messages":[]}`, http.StatusBadRequest},
	} {
		t.Run(tc.name, func(t *testing.T) {
			up := captureUpstream(t, false, `{"ok":true}`)
			p, _ := newTestProxy(t, spec, upstreamAddr(up.srv), nil, nil)
			p.providerModels = compileProviderModels(map[string][]string{"http://" + anthropicHost: {"big-1"}})
			req := mustProxyReq(t, http.MethodPost, "http://"+anthropicHost+"/v1/messages")
			req.Body = io.NopCloser(strings.NewReader(tc.body))
			req.ContentLength = int64(len(tc.body))
			rec := httptest.NewRecorder()
			p.servePlain(rec, req)
			if rec.Code != tc.status {
				t.Fatalf("status = %d, want %d (%q)", rec.Code, tc.status, rec.Body.String())
			}
			if tc.status == http.StatusOK {
				if !up.reached || up.body != tc.body {
					t.Fatalf("reached = %v body = %q, want the body forwarded byte for byte", up.reached, up.body)
				}
				return
			}
			if up.reached || !strings.Contains(rec.Body.String(), ruleSourceProviderModels) {
				t.Fatalf("reached = %v body = %q, want a %s refusal", up.reached, rec.Body.String(), ruleSourceProviderModels)
			}
		})
	}
}

// The sidecar's own boot path: a loaded config's provider_models reaches the proxy newServer builds, and a
// model off the list is refused on the brokered route.
func TestProviderModels_LoadedConfigReachesTheProxy(t *testing.T) {
	raw, _ := json.Marshal(map[string]any{
		"run_id": uuid.New().String(), "control_plane_url": "http://127.0.0.1:1", "run_token": "tok", "listen": "127.0.0.1:0",
		"llm_upstreams":   map[string]string{anthropicHost: "https://" + modelGateHost + "/v1"},
		"provider_models": map[string][]string{"https://" + modelGateHost + ":443": {"big-1"}},
	})
	cfg, err := LoadConfigBytes(raw)
	if err != nil {
		t.Fatalf("LoadConfigBytes: %v", err)
	}
	srv, err := newServer(context.Background(), cfg, &http.Client{Timeout: time.Second}, &bytes.Buffer{}, serverHooks{res: publicResolver{}})
	if err != nil {
		t.Fatalf("newServer: %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		_ = srv.Shutdown(ctx)
	})
	rec := httptest.NewRecorder()
	srv.proxy.ServeHTTP(rec, mustLocalReq(t, http.MethodPost, llmAnthropicPrefix+"messages", strings.NewReader(`{"model":"other-1","messages":[]}`)))
	if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), ruleSourceProviderModels) {
		t.Fatalf("status = %d body = %q, want the model refused under %s", rec.Code, rec.Body.String(), ruleSourceProviderModels)
	}
}

// Two entries naming one host and port are refused at load, whatever their paths: the proxy holds one list
// per address, and the control plane writes one (providerModelKey).
func TestProviderModels_OneAddressOneEntry(t *testing.T) {
	raw, _ := json.Marshal(map[string]any{
		"run_id": uuid.New().String(), "control_plane_url": "http://127.0.0.1:1", "run_token": "tok",
		"provider_models": map[string][]string{"https://gw.corp.example/anthropic": {"big-1"}, "https://gw.corp.example:443/openai": {"big-1"}},
	})
	if _, err := LoadConfigBytes(raw); err == nil || !strings.Contains(err.Error(), "provider_models") || !strings.Contains(err.Error(), "keep one") {
		t.Fatalf("err = %v, want the two entries refused as one address", err)
	}
	raw, _ = json.Marshal(map[string]any{
		"run_id": uuid.New().String(), "control_plane_url": "http://127.0.0.1:1", "run_token": "tok",
		"provider_models": map[string][]string{"https://gw.corp.example": {"big-1"}, "https://gw.corp.example:8443": {"big-1"}},
	})
	if _, err := LoadConfigBytes(raw); err != nil {
		t.Fatalf("two ports of one host: %v", err)
	}
}

// A model named in the path is held to the list too: a listed body model does not carry an unlisted
// deployment or engine through.
func TestProviderModels_PathModelHeld(t *testing.T) {
	for _, tc := range []struct {
		name, route string
		status      int
	}{
		{"deployment listed", llmOpenAIPrefix + "deployments/big-1/chat/completions", http.StatusOK},
		{"deployment not listed", llmOpenAIPrefix + "deployments/unlisted-9/chat/completions", http.StatusForbidden},
		{"engine listed", llmOpenAIPrefix + "engines/big-1/completions", http.StatusOK},
		{"engine not listed", llmOpenAIPrefix + "engines/unlisted-9/completions", http.StatusForbidden},
		{"deployment not listed, capitalised", llmOpenAIPrefix + "Deployments/unlisted-9/chat/completions", http.StatusForbidden},
		{"deployment not listed, upper case", llmOpenAIPrefix + "DEPLOYMENTS/unlisted-9/chat/completions", http.StatusForbidden},
		{"engine not listed, capitalised", llmOpenAIPrefix + "Engines/unlisted-9/completions", http.StatusForbidden},
		{"engine not listed, upper case", llmOpenAIPrefix + "ENGINES/unlisted-9/completions", http.StatusForbidden},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, up, buf := providerGateProxy(t, []string{"big-1"}, nil)
			rec := httptest.NewRecorder()
			p.ServeHTTP(rec, mustLocalReq(t, http.MethodPost, tc.route, strings.NewReader(`{"model":"big-1"}`)))
			if rec.Code != tc.status {
				t.Fatalf("status = %d, want %d (%q)", rec.Code, tc.status, rec.Body.String())
			}
			if tc.status == http.StatusOK {
				if !up.reached {
					t.Fatal("a listed path model must be forwarded")
				}
				return
			}
			if d := lastDecision(t, buf); up.reached || d.RuleSource != ruleSourceProviderModels || !strings.Contains(d.Cause, `"unlisted-9"`) {
				t.Fatalf("reached = %v decision = %+v, want a %s refusal naming the path's model", up.reached, d, ruleSourceProviderModels)
			}
		})
	}
}

// The plain lane holds a path's model to the list too, in any case.
func TestProviderModels_PathModelHeldPlainLane(t *testing.T) {
	spec := types.RunPolicySpec{AllowedDomains: []string{openaiHost}}
	for _, tc := range []struct {
		path   string
		status int
	}{
		{"/v1/deployments/big-1/chat/completions", http.StatusOK},
		{"/v1/deployments/unlisted-9/chat/completions", http.StatusForbidden},
		{"/v1/Deployments/unlisted-9/chat/completions", http.StatusForbidden},
		{"/v1/DEPLOYMENTS/unlisted-9/chat/completions", http.StatusForbidden},
		{"/v1/Engines/unlisted-9/completions", http.StatusForbidden},
		{"/v1/ENGINES/unlisted-9/completions", http.StatusForbidden},
	} {
		t.Run(tc.path, func(t *testing.T) {
			up := captureUpstream(t, false, `{"ok":true}`)
			p, _ := newTestProxy(t, spec, upstreamAddr(up.srv), nil, nil)
			p.providerModels = compileProviderModels(map[string][]string{"http://" + openaiHost: {"big-1"}})
			const body = `{"model":"big-1"}`
			req := mustProxyReq(t, http.MethodPost, "http://"+openaiHost+tc.path)
			req.Body = io.NopCloser(strings.NewReader(body))
			req.ContentLength = int64(len(body))
			rec := httptest.NewRecorder()
			p.servePlain(rec, req)
			if rec.Code != tc.status {
				t.Fatalf("status = %d, want %d (%q)", rec.Code, tc.status, rec.Body.String())
			}
			if tc.status != http.StatusOK && (up.reached || !strings.Contains(rec.Body.String(), `\"unlisted-9\"`)) {
				t.Fatalf("reached = %v body = %q, want a refusal naming the path's model", up.reached, rec.Body.String())
			}
		})
	}
}

// The provider's key is injected by host, whatever the port, so a forwarding lane refuses another port of a
// host whose list is for one port, even for a listed model: that port has no list to hold the call to.
func TestProviderModels_OtherPortRefused(t *testing.T) {
	const listed = `{"model":"big-1","messages":[]}`
	t.Run("plain lane", func(t *testing.T) {
		for _, body := range []string{listed, `{"model":"other-1","messages":[]}`} {
			up := captureUpstream(t, false, `{"ok":true}`)
			p, _ := newTestProxy(t, types.RunPolicySpec{AllowedDomains: []string{anthropicHost}}, upstreamAddr(up.srv), nil, nil)
			p.providerModels = compileProviderModels(map[string][]string{"https://" + anthropicHost: {"big-1"}})
			req := mustProxyReq(t, http.MethodPost, "https://"+anthropicHost+":8443/v1/messages")
			req.Body = io.NopCloser(strings.NewReader(body))
			req.ContentLength = int64(len(body))
			rec := httptest.NewRecorder()
			p.servePlain(rec, req)
			if rec.Code != http.StatusForbidden || up.reached || !strings.Contains(rec.Body.String(), ruleSourceProviderModels) ||
				!strings.Contains(rec.Body.String(), "this port of the model provider") {
				t.Fatalf("%s: status = %d reached = %v body = %q, want the other port refused", body, rec.Code, up.reached, rec.Body.String())
			}
		}
	})
	// A host that only begins like a listed one is another host: its ports are not the listed host's.
	t.Run("host sharing a prefix", func(t *testing.T) {
		const body = `{"model":"other-1","messages":[]}`
		up := captureUpstream(t, false, `{"ok":true}`)
		p, _ := newTestProxy(t, types.RunPolicySpec{AllowedDomains: []string{"gw.corp"}}, upstreamAddr(up.srv), nil, nil)
		p.providerModels = compileProviderModels(map[string][]string{"https://gw.corp.example": {"big-1"}})
		req := mustProxyReq(t, http.MethodPost, "http://gw.corp:8443/v1/messages")
		req.Body = io.NopCloser(strings.NewReader(body))
		req.ContentLength = int64(len(body))
		rec := httptest.NewRecorder()
		p.servePlain(rec, req)
		if rec.Code != http.StatusOK || !up.reached {
			t.Fatalf("status = %d reached = %v body = %q, want gw.corp untouched by gw.corp.example's list", rec.Code, up.reached, rec.Body.String())
		}
	})
	t.Run("terminated tunnel", func(t *testing.T) {
		buf := &bytes.Buffer{}
		p := newProxy(Options{RunID: uuid.New(), Policy: CompilePolicy(types.RunPolicySpec{}), Resolver: publicResolver{},
			Sink: &decisionSink{out: buf, ch: make(chan queuedDecision, 64)},
			Dial: func(context.Context, string, string) (net.Conn, error) {
				return nil, errors.New("no network in this test")
			}})
		withProviderList(p, nil)
		rec := httptest.NewRecorder()
		p.serveMITMRequest(rec, httptest.NewRequest(http.MethodPost, "https://"+anthropicHost+":8443/v1/messages", strings.NewReader(listed)), anthropicHost, 8443)
		if d := lastDecision(t, buf); rec.Code != http.StatusForbidden || d.RuleSource != ruleSourceProviderModels || d.Cause != providerOtherPortRefusal {
			t.Fatalf("status = %d decision = %+v, want the other port refused under %s", rec.Code, d, ruleSourceProviderModels)
		}
	})
}

// A terminated via_org request is judged as one to port 443, whatever port the tunnel was opened on: the
// organisation dials 443 alone, so the list keyed by the https address holds it.
func TestProviderModels_ViaOrgTerminatedJudgedOn443(t *testing.T) {
	for _, tc := range []struct {
		body      string
		forwarded bool
	}{
		{`{"model":"big-1","messages":[]}`, true},
		{`{"model":"other-1","messages":[]}`, false},
	} {
		p := newProxy(Options{RunID: uuid.New(), Policy: CompilePolicy(types.RunPolicySpec{}),
			ViaOrgRoutes: []ViaOrgRoute{{GrantID: uuid.New(), Host: anthropicHost}}})
		withProviderList(p, nil)
		rec := httptest.NewRecorder()
		p.serveMITMRequest(rec, httptest.NewRequest(http.MethodPost, "https://"+anthropicHost+":8443/v1/messages", strings.NewReader(tc.body)), anthropicHost, 8443)
		handed := rec.Code == http.StatusBadGateway && strings.Contains(rec.Body.String(), "control plane url not configured")
		if handed != tc.forwarded || (!tc.forwarded && !strings.Contains(rec.Body.String(), `\"other-1\"`)) {
			t.Fatalf("%s: status = %d body = %q, want forwarded = %v", tc.body, rec.Code, rec.Body.String(), tc.forwarded)
		}
	}
}

// Each sentence of a provider-list refusal names the provider's list, never an allowed_models list the
// run does not have.
func TestProviderModels_SentencesNameTheProviderList(t *testing.T) {
	for _, tc := range []struct{ route, body string }{
		{llmAnthropicPrefix + "messages/batches", `{"requests":[]}`},
		{llmOpenAIPrefix + "embeddings", `{"model":"big-1"}`},
	} {
		p, _, buf := providerGateProxy(t, []string{"big-1"}, nil)
		rec := httptest.NewRecorder()
		p.ServeHTTP(rec, mustLocalReq(t, http.MethodPost, tc.route, strings.NewReader(tc.body)))
		d := lastDecision(t, buf)
		if !strings.HasSuffix(d.Cause, providerModelsList) || strings.Contains(d.Cause, allowedModelsList) {
			t.Errorf("%s: cause = %q, want it to name %q", tc.route, d.Cause, providerModelsList)
		}
	}
	err := (&Config{ProviderModels: map[string][]string{"https://gw.corp.example": {"a", "a"}}}).validateProviderModels()
	if err == nil || strings.Count(err.Error(), "config:") != 1 || strings.Contains(err.Error(), "allowed_models") {
		t.Errorf("err = %v, want one config: prefix and no allowed_models", err)
	}
}

// The shared opaque-tunnel boundary holds a provider's list whatever the host check knows: with only the
// list set (no model upstream, no model host), a CONNECT to the listed host and port is refused. An opaque
// tunnel to another port of that host is this boundary's to leave to the policy only because it carries
// no provider key (that is injected on the forwarding lanes, which refuse that port: TestProviderModels_OtherPortRefused).
func TestProviderModels_OpaqueTunnelBoundary(t *testing.T) {
	const gw = "gw.corp.example"
	newP := func(buf *bytes.Buffer) *Proxy {
		p := newProxy(Options{
			RunID:    uuid.New(),
			Policy:   CompilePolicy(types.RunPolicySpec{AllowedDomains: []string{gw}}),
			Sink:     &decisionSink{out: buf, ch: make(chan queuedDecision, 64)},
			Resolver: publicResolver{},
		})
		p.providerModels = compileProviderModels(map[string][]string{"https://" + gw + ":443": {"big-1"}})
		return p
	}
	if newP(&bytes.Buffer{}).isLLMHost(gw) {
		t.Fatal("the fixture's host reads as a model host; this test is about one that does not")
	}
	buf := &bytes.Buffer{}
	rec := httptest.NewRecorder()
	newP(buf).handleConnect(rec, httptest.NewRequest(http.MethodConnect, gw+":443", nil))
	if rec.Code != http.StatusForbidden || rec.Header().Get(egressHeaderReason) != ruleSourceProviderModels {
		t.Fatalf("listed port: status = %d reason = %q body = %q, want the tunnel refused", rec.Code, rec.Header().Get(egressHeaderReason), rec.Body.String())
	}
	if d := lastDecision(t, buf); d.RuleSource != ruleSourceProviderModels {
		t.Fatalf("listed port: decision = %+v, want a %s row", d, ruleSourceProviderModels)
	}
	buf = &bytes.Buffer{}
	rec = httptest.NewRecorder()
	newP(buf).handleConnect(rec, httptest.NewRequest(http.MethodConnect, gw+":8443", nil))
	if rec.Header().Get(egressHeaderReason) == ruleSourceProviderModels || strings.Contains(buf.String(), ruleSourceProviderModels) {
		t.Fatalf("another port: status = %d reason = %q, want the opaque boundary to leave it to the policy", rec.Code, rec.Header().Get(egressHeaderReason))
	}
}
