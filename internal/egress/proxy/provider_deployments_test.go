// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package proxy

import (
	"bytes"
	"compress/gzip"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/egress"
	"github.com/cjohnstoniv/wardyn/internal/modelusage"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// The gateway of these tests is modelGateProxy's: https://llm-gateway.corp.internal/v1, so its routes are
// written with the /v1 base path, as a route is the full path the gateway is sent.
const (
	depBase     = "https://" + modelGateHost + "/v1"
	depInfer    = "/v1/deployments/{id}/infer"
	declaredURL = llmAnthropicPrefix + "deployments/dep-1/infer"         // the declared route, brokered
	knownURL    = llmOpenAIPrefix + "deployments/dep-1/chat/completions" // a known route under a deployment, brokered
)

func depConfig() ProviderDeploymentsConfig {
	return ProviderDeploymentsConfig{
		Map:    map[string]string{"dep-1": "big-1"},
		Routes: []DeploymentRouteConfig{{Path: depInfer, Shape: "openai_chat"}},
	}
}

// deploymentProxy is providerGateProxy listing big-1 and small-1, with cfg compiled in at the gateway's address.
func deploymentProxy(t *testing.T, allowed []string, cfg ProviderDeploymentsConfig) (*Proxy, *capturedUpstream, *bytes.Buffer) {
	t.Helper()
	p, up, buf := providerGateProxy(t, []string{"big-1", "small-1"}, allowed)
	p.providerDeployments = compileProviderDeployments(map[string]ProviderDeploymentsConfig{depBase: cfg})
	return p, up, buf
}

func callDep(t *testing.T, p *Proxy, method, route, body string) *httptest.ResponseRecorder {
	t.Helper()
	rec := httptest.NewRecorder()
	p.ServeHTTP(rec, mustLocalReq(t, method, route, strings.NewReader(body)))
	return rec
}

// wantDepRefused asserts a refusal at status, from source, whose decision cause contains cause, and that the
// upstream was not reached.
func wantDepRefused(t *testing.T, rec *httptest.ResponseRecorder, up *capturedUpstream, buf *bytes.Buffer, status int, source, cause string) {
	t.Helper()
	if rec.Code != status {
		t.Fatalf("status = %d, want %d (body %q)", rec.Code, status, rec.Body.String())
	}
	if up.reached {
		t.Fatal("a refused request must never reach the upstream")
	}
	d := lastDecision(t, buf)
	if d.Decision != egress.Deny || d.RuleSource != source || !strings.Contains(d.Cause, cause) {
		t.Fatalf("decision = %+v, want a %s deny with cause containing %q", d, source, cause)
	}
}

func wantDepForwarded(t *testing.T, rec *httptest.ResponseRecorder, up *capturedUpstream, body string) {
	t.Helper()
	if rec.Code != http.StatusOK || !up.reached || up.body != body {
		t.Fatalf("status = %d reached = %v upstream body = %q, want a 200 forwarded byte for byte as %q (answer %q)", rec.Code, up.reached, up.body, body, rec.Body.String())
	}
}

func TestProviderDeployments_DeclaredRoutePasses(t *testing.T) {
	p, up, _ := deploymentProxy(t, []string{"big-1", "small-1"}, depConfig())
	body := `{"input":"x"}`
	rec := callDep(t, p, http.MethodPost, declaredURL, body)
	wantDepForwarded(t, rec, up, body)
	if up.path != "/v1/deployments/dep-1/infer" {
		t.Fatalf("upstream path = %q", up.path)
	}
}

func TestProviderDeployments_UnmappedRefused(t *testing.T) {
	p, up, buf := deploymentProxy(t, nil, depConfig())
	rec := callDep(t, p, http.MethodPost, llmAnthropicPrefix+"deployments/dep-9/infer", `{"input":"x"}`)
	wantDepRefused(t, rec, up, buf, http.StatusForbidden, ruleSourceProviderModels, fmt.Sprintf(deploymentNotMapped, "dep-9", providerModelsList))
}

func TestProviderDeployments_NoMapKeepsTodaysRefusal(t *testing.T) {
	p, up, buf := providerGateProxy(t, []string{"big-1"}, nil)
	rec := callDep(t, p, http.MethodPost, declaredURL, `{"input":"x"}`)
	wantDepRefused(t, rec, up, buf, http.StatusForbidden, ruleSourceProviderModels, uncheckedRouteRefusalFor+providerModelsList)
	if d := lastDecision(t, buf); d.Cause != uncheckedRouteRefusalFor+providerModelsList {
		t.Fatalf("cause = %q, want exactly today's", d.Cause)
	}
}

// An unknown operation is admitted only as a POST that matches a declared route whole; a mapped id as some
// other segment promotes nothing.
func TestProviderDeployments_UndeclaredOperationRefused(t *testing.T) {
	for _, tc := range []struct{ method, route string }{
		{http.MethodPost, llmAnthropicPrefix + "deployments/dep-1/delete"},
		{http.MethodPost, llmAnthropicPrefix + "deployments/dep-1/infer/extra"},
		{http.MethodPost, llmAnthropicPrefix + "x/deployments/dep-1/infer"},
		{http.MethodPut, llmAnthropicPrefix + "deployments/dep-1/infer"},
		{http.MethodPost, llmAnthropicPrefix + "files/dep-1"},
	} {
		t.Run(tc.method+" "+tc.route, func(t *testing.T) {
			p, up, buf := deploymentProxy(t, nil, depConfig())
			rec := callDep(t, p, tc.method, tc.route, `{"input":"x"}`)
			wantDepRefused(t, rec, up, buf, http.StatusForbidden, ruleSourceProviderModels, uncheckedRouteRefusalFor+providerModelsList)
		})
	}
}

// inference_paths say how an answer is metered; they admit nothing.
func TestProviderDeployments_InferencePathsGrantNothing(t *testing.T) {
	p, up, buf := providerGateProxy(t, []string{"big-1"}, nil)
	p.inferencePaths = compileInferencePaths(map[string][]types.ProviderInferencePath{depBase: {{Path: "/v1/deployments/{name}/infer", Shape: "openai_chat"}}})
	rec := callDep(t, p, http.MethodPost, declaredURL, `{"input":"x"}`)
	wantDepRefused(t, rec, up, buf, http.StatusForbidden, ruleSourceProviderModels, uncheckedRouteRefusalFor+providerModelsList)
}

func TestProviderDeployments_ReadsPass(t *testing.T) {
	p, up, _ := deploymentProxy(t, nil, depConfig())
	rec := callDep(t, p, http.MethodGet, llmAnthropicPrefix+"deployments/dep-9", "")
	if rec.Code != http.StatusOK || !up.reached {
		t.Fatalf("a read must pass: status %d reached %v", rec.Code, up.reached)
	}
}

// The run's list holds the deployment's model too, though its own gate reads no path model. At the base this
// request is refused too, by the provider gate holding the literal dep-1 to its list, so it is not a regression
// fixture; _OverlappingIDNeedsTheMap is.
func TestProviderDeployments_KnownRouteAsymmetricLists(t *testing.T) {
	p, up, buf := deploymentProxy(t, []string{"small-1"}, depConfig())
	rec := callDep(t, p, http.MethodPost, knownURL, `{"model":"small-1","messages":[]}`)
	wantDepRefused(t, rec, up, buf, http.StatusForbidden, ruleSourceAllowedModels,
		`deployment "dep-1" serves model "big-1", which is not on this run's allowed models`)
}

func TestProviderDeployments_KnownRoutePasses(t *testing.T) {
	p, up, _ := deploymentProxy(t, []string{"big-1"}, depConfig())
	body := `{"model":"big-1","messages":[]}`
	wantDepForwarded(t, callDep(t, p, http.MethodPost, knownURL, body), up, body)
}

func TestProviderDeployments_KnownRouteAmbiguityRefused(t *testing.T) {
	for _, route := range []string{
		"deployments/dep-1/deployments/dep-1/chat/completions",
		"engines/dep-1/deployments/dep-1/chat/completions",
	} {
		p, up, buf := deploymentProxy(t, nil, depConfig())
		rec := callDep(t, p, http.MethodPost, llmOpenAIPrefix+route, `{"model":"big-1"}`)
		wantDepRefused(t, rec, up, buf, http.StatusForbidden, ruleSourceProviderModels, deploymentPathRefusalFor+providerModelsList)
	}
}

func TestProviderDeployments_KnownRouteEscapedRefused(t *testing.T) {
	p, up, buf := deploymentProxy(t, nil, depConfig())
	rec := callDep(t, p, http.MethodPost, llmOpenAIPrefix+"deployments/dep%2D1/chat/completions", `{"model":"big-1"}`)
	wantDepRefused(t, rec, up, buf, http.StatusForbidden, ruleSourceProviderModels, deploymentPathRefusalFor+providerModelsList)
}

// With a map present, a deployment named like a listed model must be mapped too: identity entries are explicit.
func TestProviderDeployments_KnownRouteUnmappedRefused(t *testing.T) {
	p, up, buf := deploymentProxy(t, nil, depConfig())
	rec := callDep(t, p, http.MethodPost, llmOpenAIPrefix+"deployments/big-1/chat/completions", `{"model":"big-1"}`)
	wantDepRefused(t, rec, up, buf, http.StatusForbidden, ruleSourceProviderModels, fmt.Sprintf(deploymentNotMapped, "big-1", providerModelsList))
}

func TestProviderDeployments_KnownRouteNoBodyModelPasses(t *testing.T) {
	p, up, _ := deploymentProxy(t, []string{"big-1"}, depConfig())
	body := `{"messages":[]}`
	wantDepForwarded(t, callDep(t, p, http.MethodPost, knownURL, body), up, body)
}

func TestProviderDeployments_BodyModelHeldToBothLists(t *testing.T) {
	for _, route := range []string{declaredURL, knownURL} {
		t.Run(route, func(t *testing.T) {
			// On the provider list, not on the run's.
			p, up, buf := deploymentProxy(t, []string{"big-1", "huge"}, depConfig())
			rec := callDep(t, p, http.MethodPost, route, `{"model":"small-1"}`)
			wantDepRefused(t, rec, up, buf, http.StatusForbidden, ruleSourceAllowedModels, `"small-1"`)
			// On the run's list, not on the provider's.
			p, up, buf = deploymentProxy(t, []string{"big-1", "huge"}, depConfig())
			rec = callDep(t, p, http.MethodPost, route, `{"model":"huge"}`)
			wantDepRefused(t, rec, up, buf, http.StatusForbidden, ruleSourceProviderModels, `"huge"`)
		})
	}
}

func TestProviderDeployments_BodyModelPresence(t *testing.T) {
	for _, route := range []string{declaredURL, knownURL} {
		for _, tc := range []struct {
			body   string
			status int
			cause  string // "" = forwarded
		}{
			{`{"input":"x"}`, 200, ""},
			{`{"model":""}`, 400, deploymentBodyModelMalformed},
			{`{"model":null}`, 400, deploymentBodyModelMalformed},
			{`{"model":7}`, 400, deploymentBodyModelMalformed},
			{`{"model":["a"]}`, 400, deploymentBodyModelMalformed},
			{`{"model":{}}`, 400, deploymentBodyModelMalformed},
			{`{"model":"big-1"}`, 200, ""},
			{`{"model":"other"}`, 403, `"other"`},
		} {
			t.Run(route+" "+tc.body, func(t *testing.T) {
				p, up, buf := deploymentProxy(t, []string{"big-1"}, depConfig())
				rec := callDep(t, p, http.MethodPost, route, tc.body)
				if tc.cause == "" {
					wantDepForwarded(t, rec, up, tc.body)
					return
				}
				d := lastDecision(t, buf)
				if rec.Code != tc.status || up.reached || !strings.Contains(d.Cause, tc.cause) {
					t.Fatalf("status %d reached %v cause %q, want %d, not reached, cause containing %q", rec.Code, up.reached, d.Cause, tc.status, tc.cause)
				}
			})
		}
	}
}

func TestBodyModelField(t *testing.T) {
	for _, tc := range []struct {
		body    string
		model   string
		present bool
		err     bool
	}{
		{`{"a":1}`, "", false, false},
		{`{"a":{"model":"x"}}`, "", false, false},
		{`{"model":""}`, "", true, false},
		{`{"model":null}`, "", true, false},
		{`{"model":7}`, "", true, false},
		{`{"model":"x"}`, "x", true, false},
		{`{"Model":"x"}`, "", true, false},
		{`{"MODEL":"x"}`, "", true, false},
		{`{"model":"x","model":"y"}`, "", false, true},
		{`{"model":"x","Model":"y"}`, "", false, true},
		{`{"model":"x"} {}`, "", false, true},
		{`[]`, "", false, true},
		{``, "", false, true},
	} {
		model, present, err := bodyModelField([]byte(tc.body))
		if model != tc.model || present != tc.present || (err != nil) != tc.err {
			t.Errorf("bodyModelField(%q) = (%q, %v, %v), want (%q, %v, err %v)", tc.body, model, present, err, tc.model, tc.present, tc.err)
		}
	}
}

func TestProviderDeployments_BodySelectorsOnMappedRoute(t *testing.T) {
	for _, tc := range []struct {
		body   string
		status int
		cause  string // "" = passes
	}{
		{`{"model":"big-1","Model":"small-1"}`, 400, `names "Model" twice`},
		{`{"model":null}`, 400, deploymentBodyModelMalformed},
		{`{"model":""}`, 400, deploymentBodyModelMalformed},
		{`{"model":7}`, 400, deploymentBodyModelMalformed},
		{`{"Model":"big-1"}`, 400, deploymentBodyModelMalformed},
		{`{"messages":[]} {"model":"x"}`, 400, modelUnreadable},
		{`{"messages":[]}`, 200, ""},
	} {
		t.Run(tc.body, func(t *testing.T) {
			p, up, buf := deploymentProxy(t, []string{"big-1"}, depConfig())
			rec := callDep(t, p, http.MethodPost, declaredURL, tc.body)
			if tc.cause == "" {
				wantDepForwarded(t, rec, up, tc.body)
				return
			}
			wantDepRefused(t, rec, up, buf, tc.status, ruleSourceProviderModels, tc.cause)
		})
	}
}

func TestProviderDeployments_UnreadableBodyRefused(t *testing.T) {
	var gz bytes.Buffer
	zw := gzip.NewWriter(&gz)
	_, _ = zw.Write([]byte(`{"input":"x"}`))
	_ = zw.Close()
	for _, tc := range []struct{ name, body, encoding string }{
		{"gzip", gz.String(), "gzip"},
		{"not json", `not json`, ""},
		{"array", `[1]`, ""},
		{"empty", ``, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, up, buf := deploymentProxy(t, nil, depConfig())
			req := mustLocalReq(t, http.MethodPost, declaredURL, strings.NewReader(tc.body))
			if tc.encoding != "" {
				req.Header.Set("Content-Encoding", tc.encoding)
			}
			rec := httptest.NewRecorder()
			p.ServeHTTP(rec, req)
			wantDepRefused(t, rec, up, buf, http.StatusBadRequest, ruleSourceProviderModels, modelUnreadable)
		})
	}
}

func TestProviderDeployments_RerouteKeyRefused(t *testing.T) {
	for _, route := range []string{declaredURL, knownURL} {
		p, up, buf := deploymentProxy(t, nil, depConfig())
		rec := callDep(t, p, http.MethodPost, route, `{"fallbacks":["x"]}`)
		wantDepRefused(t, rec, up, buf, http.StatusForbidden, ruleSourceProviderModels, "rerouting keys")
	}
}

// The backstop for a config that skipped validation: a path two templates match is refused, never resolved by
// declaration order. Without it one order would pick v1 (small-1, allowed) and the other dep-2 (big-1, refused).
func TestProviderDeployments_AmbiguousRoutesRefused(t *testing.T) {
	routes := []DeploymentRouteConfig{{Path: "/v1/{id}/infer", Shape: "openai_chat"}, {Path: "/{id}/dep-2/infer", Shape: "openai_chat"}}
	for _, order := range [][]DeploymentRouteConfig{routes, {routes[1], routes[0]}} {
		p, up, buf := providerGateProxy(t, []string{"big-1", "small-1"}, []string{"small-1"})
		p.providerDeployments = compileProviderDeployments(map[string]ProviderDeploymentsConfig{
			depBase: {Map: map[string]string{"dep-2": "big-1", "v1": "small-1"}, Routes: order}})
		rec := callDep(t, p, http.MethodPost, llmAnthropicPrefix+"dep-2/infer", `{"input":"x"}`)
		wantDepRefused(t, rec, up, buf, http.StatusForbidden, ruleSourceProviderModels, deploymentRouteAmbiguousFor+providerModelsList)
		if rows := usageRows(t, buf); len(rows) != 0 {
			t.Fatalf("a refused call wrote usage rows: %+v", rows)
		}
	}
}

func TestConfig_ProviderDeploymentsOverlapRefused(t *testing.T) {
	routes := []DeploymentRouteConfig{{Path: "/v1/{id}/infer", Shape: "openai_chat"}, {Path: "/{id}/dep-2/infer", Shape: "openai_chat"}}
	for _, order := range [][]DeploymentRouteConfig{routes, {routes[1], routes[0]}} {
		c := Config{ProviderModels: map[string][]string{depBase: {"big-1"}},
			ProviderDeployments: map[string]ProviderDeploymentsConfig{depBase: {Map: map[string]string{"dep-1": "big-1"}, Routes: order}}}
		if err := c.validateProviderDeployments(); err == nil || !strings.Contains(err.Error(), "can match the same path") {
			t.Fatalf("err = %v, want an overlap refusal", err)
		}
	}
}

func TestProviderDeployments_CaseIsExact(t *testing.T) {
	p, up, buf := deploymentProxy(t, nil, depConfig())
	rec := callDep(t, p, http.MethodPost, llmAnthropicPrefix+"deployments/DEP-1/infer", `{"input":"x"}`)
	wantDepRefused(t, rec, up, buf, http.StatusForbidden, ruleSourceProviderModels, fmt.Sprintf(deploymentNotMapped, "DEP-1", providerModelsList))
	// A template literal is not folded: Deployments is another path.
	p, up, buf = deploymentProxy(t, nil, depConfig())
	rec = callDep(t, p, http.MethodPost, llmAnthropicPrefix+"Deployments/dep-1/infer", `{"input":"x"}`)
	wantDepRefused(t, rec, up, buf, http.StatusForbidden, ruleSourceProviderModels, "")
}

func TestProviderDeployments_BatchStillRefused(t *testing.T) {
	p, up, buf := deploymentProxy(t, nil, depConfig())
	rec := callDep(t, p, http.MethodPost, llmOpenAIPrefix+"deployments/dep-1/batches", `{}`)
	wantDepRefused(t, rec, up, buf, http.StatusForbidden, ruleSourceProviderModels, batchRefusalFor+providerModelsList)
}

func TestProviderDeployments_OtherAddressUntouched(t *testing.T) {
	p, _, _ := deploymentProxy(t, nil, depConfig())
	req := httptest.NewRequest(http.MethodPost, "/v1/deployments/dep-1/infer", strings.NewReader(`{}`))
	if dep, _, refused := p.resolveDeployment(httptest.NewRecorder(), req, modelGateHost, 8443, "v1/deployments/dep-1/infer"); refused || dep.id != "" {
		t.Fatalf("port 8443 resolved: %+v refused %v", dep, refused)
	}
}

// The base path of base_url is part of the path a route is matched against, on every lane.
func TestProviderDeployments_BasePathEveryLane(t *testing.T) {
	const base = "https://" + modelGateHost + "/inference"
	build := func() (*Proxy, *capturedUpstream, *bytes.Buffer) {
		p, up, buf := modelGateProxy(t, nil)
		gw := llmUpstream{host: modelGateHost, port: 443, prefix: "/inference"}
		p.llmUpstreams = map[string]llmUpstream{anthropicHost: gw, openaiHost: gw}
		p.providerModels = compileProviderModels(map[string][]string{base: {"big-1"}})
		p.providerDeployments = compileProviderDeployments(map[string]ProviderDeploymentsConfig{base: {
			Map: map[string]string{"dep-1": "big-1"}, Routes: []DeploymentRouteConfig{{Path: "/inference/deployments/{id}/infer", Shape: "openai_chat"}}}})
		return p, up, buf
	}
	p, up, _ := build()
	wantDepForwarded(t, callDep(t, p, http.MethodPost, llmAnthropicPrefix+"deployments/dep-1/infer", `{"input":"x"}`), up, `{"input":"x"}`)
	if up.path != "/inference/deployments/dep-1/infer" {
		t.Fatalf("upstream path = %q, want the base path joined", up.path)
	}
	p, up, buf := build()
	rec := callDep(t, p, http.MethodPost, llmAnthropicPrefix+"inference/deployments/dep-1/infer", `{"input":"x"}`)
	wantDepRefused(t, rec, up, buf, http.StatusForbidden, ruleSourceProviderModels, uncheckedRouteRefusalFor+providerModelsList)
	// A direct call is matched on its own path, as a terminated tunnel's gates are given it.
	p, _, _ = build()
	req := httptest.NewRequest(http.MethodPost, "https://"+modelGateHost+"/inference/deployments/dep-1/infer", strings.NewReader(`{"input":"x"}`))
	rel, refused := p.modelGatesRefused(httptest.NewRecorder(), req, modelGateHost, 443, "inference/deployments/dep-1/infer")
	rel()
	if refused {
		t.Fatal("a direct call on the declared route was refused")
	}
}

// Every lane reaches the gates through modelGatesRefused with the path it forwards: a plain-form call to the
// provider's host resolves the same way the brokered route does.
func TestProviderDeployments_DirectLaneEntry(t *testing.T) {
	p, _, buf := deploymentProxy(t, []string{"big-1"}, depConfig())
	for _, tc := range []struct {
		rest    string
		body    string
		refused bool
	}{
		{"v1/deployments/dep-1/infer", `{"input":"x"}`, false},
		{"v1/deployments/dep-1/chat/completions", `{"model":"big-1"}`, false},
		{"v1/deployments/dep-9/infer", `{"input":"x"}`, true},
		{"v1/deployments/dep-1/other", `{"input":"x"}`, true},
	} {
		req := httptest.NewRequest(http.MethodPost, "https://"+modelGateHost+"/"+tc.rest, strings.NewReader(tc.body))
		rel, refused := p.modelGatesRefused(httptest.NewRecorder(), req, modelGateHost, 443, tc.rest)
		rel()
		if refused != tc.refused {
			t.Errorf("%s: refused = %v, want %v (last decision %q)", tc.rest, refused, tc.refused, buf.String())
		}
	}
}

// The body is read once for both gates and the resolver.
type onceBody struct {
	r     *strings.Reader
	ended bool
}

func (b *onceBody) Read(p []byte) (int, error) {
	if b.ended {
		return 0, errors.New("the body was read again after its end")
	}
	n, err := b.r.Read(p)
	if err == io.EOF {
		b.ended = true
	}
	return n, err
}

func TestProviderDeployments_ResolvedOnce(t *testing.T) {
	p, _, _ := deploymentProxy(t, []string{"big-1"}, depConfig())
	req := httptest.NewRequest(http.MethodPost, "https://"+modelGateHost+"/v1/deployments/dep-1/chat/completions", nil)
	req.Body = io.NopCloser(&onceBody{r: strings.NewReader(`{"model":"big-1"}`)})
	rel, refused := p.modelGatesRefused(httptest.NewRecorder(), req, modelGateHost, 443, "v1/deployments/dep-1/chat/completions")
	rel()
	if refused {
		t.Fatal("refused: a second read of the body failed")
	}
	if deploymentModelOf(req) != "big-1" {
		t.Fatalf("deploymentModelOf = %q, want big-1", deploymentModelOf(req))
	}
}

// An older runner drops the map (ProxySettingProviderDeployments gates it): the run's proxy then reads the
// deployment id as a model name on a known route, and a deployment id that is also a listed model passes as that
// model rather than as the model it serves.
func TestProviderDeployments_OverlappingIDNeedsTheMap(t *testing.T) {
	cfg := ProviderDeploymentsConfig{Map: map[string]string{"big-1": "small-1"}}
	const route = llmOpenAIPrefix + "deployments/big-1/chat/completions"
	p, up, buf := deploymentProxy(t, []string{"big-1"}, cfg)
	wantDepRefused(t, callDep(t, p, http.MethodPost, route, `{"model":"big-1"}`), up, buf, http.StatusForbidden, ruleSourceAllowedModels, `deployment "big-1" serves model "small-1"`)
	p, up, _ = deploymentProxy(t, []string{"big-1"}, cfg)
	p.providerDeployments = nil
	wantDepForwarded(t, callDep(t, p, http.MethodPost, route, `{"model":"big-1"}`), up, `{"model":"big-1"}`)
}

// Meter.

const (
	meterGW     = "https://gw.test"
	meterRoute  = "/inference/deployments/{id}/infer"
	meterCall   = "/inference/deployments/dep-1/infer"
	noModelChat = `{"usage":{"prompt_tokens":5,"completion_tokens":3,"total_tokens":8}}`
)

func meterDeploymentProxy() (*Proxy, *bytes.Buffer) {
	p, buf := unparsedMeterProxy()
	p.providerDeployments = compileProviderDeployments(map[string]ProviderDeploymentsConfig{meterGW: {
		Map: map[string]string{"dep-1": "big-1"}, Routes: []DeploymentRouteConfig{{Path: meterRoute, Shape: "openai_chat"}}}})
	return p, buf
}

func TestProviderDeployments_DeclaredRouteMeteredWithoutInferencePaths(t *testing.T) {
	p, buf := meterDeploymentProxy()
	r := withRouteShape(httptest.NewRequest(http.MethodPost, llmAnthropicPrefix+"v1/x", nil), shapeAnthropic)
	if shape, model, kind := p.usagePlan(r, "gw.test", 443, meterCall, true); shape != modelusage.ShapeOpenAIChat || model != "big-1" || kind != usageParsed {
		t.Fatalf("plan = %q %q %v, want openai_chat big-1 parsed", shape, model, kind)
	}
	rows := meterDeclared(t, p, buf, "gw.test", 443, meterCall, true, chatAnswer)
	wantCounted(t, rows, 5, 3)
}

// A route the resolver refuses is never forwarded, and an unmapped id falls through to the unknown-shape row a
// brokered call has today, so no counted row is written.
func TestProviderDeployments_RefusedRouteNotMetered(t *testing.T) {
	p, buf := meterDeploymentProxy()
	rows := meterDeclared(t, p, buf, "gw.test", 443, "/inference/deployments/dep-9/infer", true, chatAnswer)
	if len(rows) != 1 || rows[0].Usage.State != "uncounted" {
		t.Fatalf("rows = %+v, want one uncounted row", rows)
	}
}

func TestProviderDeployments_MeterFallsBackToMappedModel(t *testing.T) {
	p, buf := meterDeploymentProxy()
	rows := meterDeclared(t, p, buf, "gw.test", 443, meterCall, true, noModelChat)
	wantCounted(t, rows, 5, 3)
	if rows[0].Usage.Model != "big-1" {
		t.Fatalf("declared route model = %q, want big-1, never dep-1", rows[0].Usage.Model)
	}
	// A known route: the resolver holds the mapped model on the request.
	p, buf = meterDeploymentProxy()
	r := withRouteShape(httptest.NewRequest(http.MethodPost, llmOpenAIPrefix+"v1/chat/completions", nil), shapeOpenAI)
	holdDeploymentModel(r, "big-1")
	resp := &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(noModelChat))}
	p.meterUsage(r, "gw.test", 443, "/inference/deployments/dep-1/chat/completions", true, resp, "")
	_, _ = io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	rows = usageRows(t, buf)
	wantCounted(t, rows, 5, 3)
	if rows[0].Usage.Model != "big-1" {
		t.Fatalf("known route model = %q, want big-1", rows[0].Usage.Model)
	}
}

func TestProviderDeployments_MeterPrefersMappedOverBody(t *testing.T) {
	p, buf := meterDeploymentProxy()
	r := withRouteShape(httptest.NewRequest(http.MethodPost, llmAnthropicPrefix+"v1/x", nil), shapeAnthropic)
	holdChargedBody(r, []byte(`{"model":"small-1"}`), noopRelease)
	holdDeploymentModel(r, "big-1")
	resp := &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(noModelChat))}
	p.meterUsage(r, "gw.test", 443, meterCall, true, resp, "")
	_, _ = io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	rows := usageRows(t, buf)
	wantCounted(t, rows, 5, 3)
	if rows[0].Usage.Model != "big-1" {
		t.Fatalf("model = %q, want the mapped big-1 over the body's small-1", rows[0].Usage.Model)
	}
}

// Config.

func TestConfig_ProviderDeploymentsValidation(t *testing.T) {
	good := func() Config {
		return Config{ProviderModels: map[string][]string{depBase: {"big-1"}},
			ProviderDeployments: map[string]ProviderDeploymentsConfig{depBase: depConfig()}}
	}
	for _, tc := range []struct {
		name   string
		mutate func(*Config)
		want   string // "" = valid
	}{
		{"valid", func(*Config) {}, ""},
		{"not a url", func(c *Config) {
			c.ProviderDeployments = map[string]ProviderDeploymentsConfig{"ftp://x": depConfig()}
		}, "want an http:// or https:// address"},
		{"empty map", func(c *Config) { c.ProviderDeployments[depBase] = ProviderDeploymentsConfig{} }, "must map at least one deployment"},
		{"no provider models", func(c *Config) { c.ProviderModels = nil }, "no provider_models entry has this address"},
		{"bad id", func(c *Config) {
			c.ProviderDeployments[depBase] = ProviderDeploymentsConfig{Map: map[string]string{"a/b": "big-1"}}
		}, `deployment "a/b" is not a deployment id`},
		{"model not listed", func(c *Config) {
			c.ProviderDeployments[depBase] = ProviderDeploymentsConfig{Map: map[string]string{"dep-1": "huge"}}
		}, `deployment "dep-1" maps to "huge", which provider_models does not list there`},
		{"five routes", func(c *Config) {
			var rts []DeploymentRouteConfig
			for _, s := range "abcde" {
				rts = append(rts, DeploymentRouteConfig{Path: "/" + string(s) + "/{id}/x", Shape: "openai_chat"})
			}
			c.ProviderDeployments[depBase] = ProviderDeploymentsConfig{Map: map[string]string{"dep-1": "big-1"}, Routes: rts}
		}, "5 routes, at most 4"},
		{"a built-in route", func(c *Config) {
			c.ProviderDeployments[depBase] = ProviderDeploymentsConfig{Map: map[string]string{"dep-1": "big-1"}, Routes: []DeploymentRouteConfig{{Path: "/v1/{id}/compact", Shape: "openai_chat"}}}
		}, `route "/v1/{id}/compact": ` + deploymentRouteBuiltin},
		{"a bad shape", func(c *Config) {
			c.ProviderDeployments[depBase] = ProviderDeploymentsConfig{Map: map[string]string{"dep-1": "big-1"}, Routes: []DeploymentRouteConfig{{Path: depInfer, Shape: "otel"}}}
		}, `shape "otel" is not a usage shape`},
		{"an inference path", func(c *Config) {
			c.InferencePaths = map[string][]types.ProviderInferencePath{depBase: {{Path: "/v1/deployments/{name}/infer", Shape: "openai_chat"}}}
		}, `matches the same paths as inference_paths "/v1/deployments/{name}/infer"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := good()
			tc.mutate(&c)
			err := c.validateProviderDeployments()
			switch {
			case tc.want == "" && err != nil:
				t.Fatalf("refused: %v", err)
			case tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)):
				t.Fatalf("err = %v, want it to contain %q", err, tc.want)
			}
		})
	}
}

// Built from the route slices themselves, so a route added there is covered.
func TestDeploymentRouteRefusal_CompatibleWithEveryBuiltin(t *testing.T) {
	for _, pattern := range builtinPatterns() {
		segs := make([]string, len(pattern))
		for i, s := range pattern {
			segs[i] = strings.ReplaceAll(s, "*", "x")
		}
		var template string
		if len(segs) == 1 {
			template = "/v1/{id}/" + segs[0]
		} else {
			template = "/v1/{id}/" + strings.Join(segs[1:], "/")
		}
		if err := DeploymentRouteRefusal(template); err == nil || err.Error() != deploymentRouteBuiltin {
			t.Errorf("%s (from %v): err = %v, want the compatibility sentence", template, pattern, err)
		}
	}
	for _, template := range []string{"/v1/{id}/compact", "/v1/{id}/count_tokens", "/{id}/batches", "/gw/{id}/batches", "/a/{id}/x/parts", "/a/uploads/{id}/complete",
		"/deployments/{id}/messages", "/deployments/{id}/responses/compact", "/deployments/{id}/chat/completions", "/deployments/{id}/files"} {
		if err := DeploymentRouteRefusal(template); err == nil || err.Error() != deploymentRouteBuiltin {
			t.Errorf("%s: err = %v, want the compatibility sentence", template, err)
		}
	}
	for _, template := range []string{"/deployments/{id}/infer", "/v1/{id}/compactify", "/v1/{id}/count", "/{id}/parts/x"} {
		if err := DeploymentRouteRefusal(template); err != nil {
			t.Errorf("%s: refused: %v", template, err)
		}
	}
}

// A config that skipped validation can declare /v1/{id}/compact with the id "responses" mapped: the built-in
// path is still never a declared route, so admission and metering agree.
func TestMatchDeploymentRoute_BuiltinPathNeverMatches(t *testing.T) {
	set := compileProviderDeployments(map[string]ProviderDeploymentsConfig{depBase: {
		Map: map[string]string{"responses": "big-1"}, Routes: []DeploymentRouteConfig{{Path: "/v1/{id}/compact", Shape: "openai_chat"}}}})[localModelKey(modelGateHost, 443)]
	if routes, _ := matchDeploymentRoute(set, "/v1/responses/compact"); len(routes) != 0 {
		t.Fatalf("a built-in path matched a declared route: %+v", routes)
	}
	if routes, id := matchDeploymentRoute(set, "/v1/dep/compact"); len(routes) != 1 || id != "dep" {
		t.Fatalf("a non-built-in path did not match: %+v %q", routes, id)
	}
	// The resolver takes the known-route branch, finds no deployment segment, and the provider gate judges the body model.
	p, up, _ := providerGateProxy(t, []string{"big-1"}, nil)
	p.providerDeployments = compileProviderDeployments(map[string]ProviderDeploymentsConfig{depBase: {
		Map: map[string]string{"responses": "big-1"}, Routes: []DeploymentRouteConfig{{Path: "/v1/{id}/compact", Shape: "openai_chat"}}}})
	body := `{"model":"big-1","input":"x"}`
	wantDepForwarded(t, callDep(t, p, http.MethodPost, llmOpenAIPrefix+"responses/compact", body), up, body)
	// The meter's step 1b gives no plan; Classify reads it as the Responses API.
	mp, _ := unparsedMeterProxy()
	mp.providerDeployments = p.providerDeployments
	r := withRouteShape(httptest.NewRequest(http.MethodPost, "/v1/responses/compact", nil), shapeOpenAI)
	if _, _, ok := mp.deploymentRouteUsage(r, modelGateHost, 443, "/v1/responses/compact"); ok {
		t.Fatal("step 1b planned a built-in path")
	}
	bare, _ := unparsedMeterProxy()
	gotShape, gotModel, gotKind := mp.usagePlan(r, modelGateHost, 443, "/v1/responses/compact", true)
	wantShape, wantModel, wantKind := bare.usagePlan(r, modelGateHost, 443, "/v1/responses/compact", true)
	if gotShape != wantShape || gotModel != wantModel || gotKind != wantKind {
		t.Fatalf("plan = %q %q %v, want the plan a proxy with no deployments makes: %q %q %v", gotShape, gotModel, gotKind, wantShape, wantModel, wantKind)
	}
}

func TestConfig_ProviderNamesValidation(t *testing.T) {
	for _, tc := range []struct {
		key, name, want string
	}{
		{"https://gw.corp.example:443", "Corp gateway", ""},
		{"ftp://gw", "x", "want an http:// or https:// address"},
		{"https://gw", "", "a name of 1 to 100 characters with no control character"},
		{"https://gw", strings.Repeat("n", 101), "a name of 1 to 100 characters"},
		{"https://gw", "a\nb", "no control character"},
	} {
		c := Config{ProviderNames: map[string]string{tc.key: tc.name}}
		err := c.validateProviderNames()
		switch {
		case tc.want == "" && err != nil:
			t.Errorf("%q refused: %v", tc.name, err)
		case tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)):
			t.Errorf("%q: err = %v, want %q", tc.name, err, tc.want)
		}
	}
}

// A template that names a deployment other than {id}, or a path that does, is never one call to the mapped
// deployment: the resolver, the meter and the load check agree. A route with an unprefixed {id} stays valid.
func TestProviderDeployments_ConflictingSelectorNotMatched(t *testing.T) {
	for _, tc := range []struct {
		name, template, route string
	}{
		{"a literal selector before the placeholder", "/v1/deployments/other/{id}/infer", "deployments/other/dep-1/infer"},
		{"an engines selector in another case", "/v1/Engines/other/{id}/infer", "Engines/other/dep-1/infer"},
		{"a selector after the placeholder", "/v1/{id}/deployments/other/infer", "dep-1/deployments/other/infer"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := ProviderDeploymentsConfig{Map: map[string]string{"dep-1": "big-1"}, Routes: []DeploymentRouteConfig{{Path: tc.template, Shape: "openai_chat"}}}
			p, up, buf := deploymentProxy(t, nil, cfg)
			rec := callDep(t, p, http.MethodPost, llmAnthropicPrefix+tc.route, `{"input":"x"}`)
			wantDepRefused(t, rec, up, buf, http.StatusForbidden, ruleSourceProviderModels, uncheckedRouteRefusalFor+providerModelsList)
			r := httptest.NewRequest(http.MethodPost, "/"+tc.route, nil)
			if _, _, ok := p.deploymentRouteUsage(r, modelGateHost, 443, "/v1/"+tc.route); ok {
				t.Fatal("the meter read a route the resolver refused")
			}
			c := Config{ProviderModels: map[string][]string{depBase: {"big-1"}}, ProviderDeployments: map[string]ProviderDeploymentsConfig{depBase: cfg}}
			if err := c.validateProviderDeployments(); err == nil || !strings.Contains(err.Error(), "must not name") {
				t.Fatalf("load err = %v, want a refusal of the template", err)
			}
		})
	}
}

// The same agreement on a path that a valid template matches: only the selector the placeholder fills is allowed.
func TestProviderDeployments_PlaceholderSelectorStillMatches(t *testing.T) {
	for _, tc := range []struct{ template, route string }{
		{"/v1/deployments/{id}/infer", "deployments/dep-1/infer"},
		{"/v1/engines/{id}/infer", "engines/dep-1/infer"},
		{"/v1/{id}/infer", "dep-1/infer"},
	} {
		cfg := ProviderDeploymentsConfig{Map: map[string]string{"dep-1": "big-1"}, Routes: []DeploymentRouteConfig{{Path: tc.template, Shape: "openai_chat"}}}
		p, up, _ := deploymentProxy(t, nil, cfg)
		wantDepForwarded(t, callDep(t, p, http.MethodPost, llmAnthropicPrefix+tc.route, `{"input":"x"}`), up, `{"input":"x"}`)
		r := httptest.NewRequest(http.MethodPost, "/"+tc.route, nil)
		if shape, model, ok := p.deploymentRouteUsage(r, modelGateHost, 443, "/v1/"+tc.route); !ok || model != "big-1" || shape != modelusage.ShapeOpenAIChat {
			t.Fatalf("%s: meter = %q %q %v", tc.template, shape, model, ok)
		}
	}
}

// More deployments than the control plane stores is refused at load, before the map is walked.
func TestConfig_ProviderDeploymentsCapAtLoad(t *testing.T) {
	m := map[string]string{}
	for i := range types.MaxProviderDeployments + 1 {
		m[fmt.Sprintf("dep-%d", i)] = "big-1"
	}
	c := Config{ProviderModels: map[string][]string{depBase: {"big-1"}}, ProviderDeployments: map[string]ProviderDeploymentsConfig{depBase: {Map: m}}}
	if err := c.validateProviderDeployments(); err == nil || !strings.Contains(err.Error(), "at most 64") {
		t.Fatalf("err = %v, want the 64 cap", err)
	}
}

// A resolved deployment is held to the run's allowed_models list whether or not the gateway's host is one the proxy
// otherwise classifies as a model host: the provider's broader list never stands in for the run's narrower one.
func TestProviderDeployments_RunListAppliesWithoutHostClassification(t *testing.T) {
	const host, route = "gw.unclassified.test", "/v1/deployments/dep-1/infer"
	for _, tc := range []struct {
		allowed []string
		refused bool
	}{{[]string{"small-1"}, true}, {[]string{"big-1"}, false}} {
		p, _, buf := modelGateProxy(t, tc.allowed)
		address := "https://" + host + "/v1"
		p.providerModels = compileProviderModels(map[string][]string{address: {"big-1", "small-1"}})
		p.providerDeployments = compileProviderDeployments(map[string]ProviderDeploymentsConfig{address: depConfig()})
		if p.isLLMHost(host) {
			t.Fatal("the test host must not be classified as a model host")
		}
		rec := httptest.NewRecorder()
		r := httptest.NewRequest(http.MethodPost, route, strings.NewReader(`{"input":"x"}`))
		release, refused := p.modelGatesRefused(rec, r, host, 443, route)
		release()
		if refused != tc.refused {
			t.Fatalf("allowed %v: refused = %v (status %d), want %v", tc.allowed, refused, rec.Code, tc.refused)
		}
		if tc.refused {
			if d := lastDecision(t, buf); d.RuleSource != ruleSourceAllowedModels || !strings.Contains(d.Cause, "dep-1") || !strings.Contains(d.Cause, "big-1") {
				t.Fatalf("decision = %+v, want an allowed_models deny naming big-1", d)
			}
		}
	}
}

// A deployment request's query, on a declared route or a known model route, must not name a deployment or a
// model: a gateway that takes the selector from the query would serve an unmapped one with the brokered key.
// Other parameters stay allowed.
func TestProviderDeployments_QuerySelectorRefused(t *testing.T) {
	for _, q := range []string{
		"?deployment=dep-9", "?deployments=dep-9", "?engine=dep-9", "?model=other-9", "?model_id=other-9",
		"?MODEL=other-9", "?Model_Id=other-9", "?api-version=1&deployment=dep-9&model=other-9", "?%6Dodel=other-9", "?x=1;model=other-9",
	} {
		t.Run(q, func(t *testing.T) {
			p, up, buf := deploymentProxy(t, nil, depConfig())
			// A known model route, with a body the model gates admit: only the query separates it from a forwarded call.
			rec := callDep(t, p, http.MethodPost, knownURL+q, `{"model":"big-1","messages":[]}`)
			wantDepRefused(t, rec, up, buf, http.StatusForbidden, ruleSourceProviderModels, deploymentQuerySelectorFor+providerModelsList)
			rec = callDep(t, p, http.MethodPost, declaredURL+q, `{"input":"x"}`)
			wantDepRefused(t, rec, up, buf, http.StatusForbidden, ruleSourceProviderModels, deploymentQuerySelectorFor+providerModelsList)
			r := httptest.NewRequest(http.MethodPost, "/v1/deployments/dep-1/infer"+q, nil)
			if _, _, ok := p.deploymentRouteUsage(r, modelGateHost, 443, "/v1/deployments/dep-1/infer"); ok {
				t.Fatal("the meter read a declared route the resolver refused")
			}
		})
	}
	// Any other parameter is forwarded on a known model route as well.
	pk, upk, _ := deploymentProxy(t, nil, depConfig())
	knownBody := `{"model":"big-1","messages":[]}`
	wantDepForwarded(t, callDep(t, pk, http.MethodPost, knownURL+"?api-version=2024-01-01", knownBody), upk, knownBody)
	// Any other parameter is forwarded, and the call is metered.
	p, up, _ := deploymentProxy(t, nil, depConfig())
	wantDepForwarded(t, callDep(t, p, http.MethodPost, declaredURL+"?api-version=2024-01-01&stream=true", `{"input":"x"}`), up, `{"input":"x"}`)
	r := httptest.NewRequest(http.MethodPost, "/v1/deployments/dep-1/infer?api-version=2024-01-01", nil)
	if shape, model, ok := p.deploymentRouteUsage(r, modelGateHost, 443, "/v1/deployments/dep-1/infer"); !ok || model != "big-1" || shape != modelusage.ShapeOpenAIChat {
		t.Fatalf("meter = %q %q %v, want openai_chat big-1", shape, model, ok)
	}
}

// Every lane hands the resolver the path it forwards, each through its own entry point: the brokered route, the
// plain forward lane, a terminated tunnel and a via_org request. On each, a declared route with an unmapped id
// is refused by the deployment rule (so the route was matched), and an operation it does not declare is refused as
// an unchecked route. A mapped id is forwarded where the lane can forward.
func TestProviderDeployments_EveryLane(t *testing.T) {
	const (
		declared = "/deployments/{id}/infer"
		unmapped = "deployments/dep-9/infer"
		other    = "deployments/dep-1/other"
		mapped   = "deployments/dep-1/infer"
		body     = `{"input":"x"}`
	)
	cfg := ProviderDeploymentsConfig{Map: map[string]string{"dep-1": "big-1"}, Routes: []DeploymentRouteConfig{{Path: declared, Shape: "openai_chat"}}}
	configure := func(p *Proxy, address string) {
		p.providerModels = compileProviderModels(map[string][]string{address: {"big-1", "small-1"}})
		p.providerDeployments = compileProviderDeployments(map[string]ProviderDeploymentsConfig{address: cfg})
	}
	const notMapped = "is not one the model provider maps to a listed model"
	const unchecked = "cannot be checked against"

	t.Run("brokered route", func(t *testing.T) {
		for rest, want := range map[string]string{unmapped: notMapped, other: unchecked} {
			p, up, _ := providerGateProxy(t, []string{"big-1"}, nil)
			p.providerDeployments = compileProviderDeployments(map[string]ProviderDeploymentsConfig{depBase: {Map: cfg.Map, Routes: []DeploymentRouteConfig{{Path: "/v1" + declared, Shape: "openai_chat"}}}})
			rec := callDep(t, p, http.MethodPost, llmAnthropicPrefix+rest, body)
			if rec.Code != http.StatusForbidden || up.reached || !strings.Contains(rec.Body.String(), want) {
				t.Errorf("%s: status %d reached %v body %q", rest, rec.Code, up.reached, rec.Body.String())
			}
		}
		p, up, _ := providerGateProxy(t, []string{"big-1"}, nil)
		p.providerDeployments = compileProviderDeployments(map[string]ProviderDeploymentsConfig{depBase: {Map: cfg.Map, Routes: []DeploymentRouteConfig{{Path: "/v1" + declared, Shape: "openai_chat"}}}})
		wantDepForwarded(t, callDep(t, p, http.MethodPost, llmAnthropicPrefix+mapped, body), up, body)
	})

	t.Run("plain lane", func(t *testing.T) {
		spec := types.RunPolicySpec{AllowedDomains: []string{anthropicHost}}
		for _, tc := range []struct {
			rest, want string
			status     int
		}{{unmapped, notMapped, http.StatusForbidden}, {other, unchecked, http.StatusForbidden}, {mapped, "", http.StatusOK}} {
			up := captureUpstream(t, false, `{"ok":true}`)
			p, _ := newTestProxy(t, spec, upstreamAddr(up.srv), nil, nil)
			configure(p, "http://"+anthropicHost)
			req := mustProxyReq(t, http.MethodPost, "http://"+anthropicHost+"/"+tc.rest)
			req.Body = io.NopCloser(strings.NewReader(body))
			req.ContentLength = int64(len(body))
			rec := httptest.NewRecorder()
			p.servePlain(rec, req)
			if rec.Code != tc.status || (tc.status == http.StatusOK) != up.reached || !strings.Contains(rec.Body.String(), tc.want) {
				t.Errorf("%s: status %d reached %v body %q", tc.rest, rec.Code, up.reached, rec.Body.String())
			}
		}
	})

	t.Run("terminated tunnel", func(t *testing.T) {
		for _, tc := range []struct{ rest, want string }{{unmapped, notMapped}, {other, unchecked}} {
			p := newProxy(Options{RunID: uuid.New(), Policy: CompilePolicy(types.RunPolicySpec{}), Resolver: publicResolver{}})
			configure(p, "https://"+anthropicHost)
			req := httptest.NewRequest(http.MethodPost, "https://"+anthropicHost+"/"+tc.rest, strings.NewReader(body))
			rec := httptest.NewRecorder()
			p.serveMITMRequest(rec, req, anthropicHost, 443)
			if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), tc.want) {
				t.Errorf("%s: status %d body %q", tc.rest, rec.Code, rec.Body.String())
			}
		}
	})

	t.Run("via_org", func(t *testing.T) {
		for _, tc := range []struct {
			rest, want string
			status     int
		}{{unmapped, notMapped, http.StatusForbidden}, {other, unchecked, http.StatusForbidden}, {mapped, "", http.StatusOK}} {
			f := newLaptopFixture(t)
			f.p.viaOrgRoutes = append(f.p.viaOrgRoutes, ViaOrgRoute{GrantID: f.header, Host: anthropicHost})
			configure(f.p, "https://"+anthropicHost)
			req, _ := http.NewRequest(http.MethodPost, "http://"+anthropicHost+"/"+tc.rest, strings.NewReader(body))
			resp := proxyDoHandler(t, f.p, req)
			got := readAll(t, resp)
			if resp.StatusCode != tc.status || !strings.Contains(got, tc.want) || (tc.status == http.StatusOK) != (f.cpSeen == 1) {
				t.Errorf("%s: status %d reached the organisation %d times, body %q", tc.rest, resp.StatusCode, f.cpSeen, got)
			}
		}
	})
}
