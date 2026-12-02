// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package proxy

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/egress"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

const (
	declaredGateway = "https://gw.test"
	declaredPath    = "/inference/deployments/{deployment}/infer"
	declaredCall    = "/inference/deployments/dep-7f3a9c/infer"
	anthropicAnswer = `{"id":"m","model":"m-1","usage":{"input_tokens":11,"output_tokens":7}}`
	chatAnswer      = `{"id":"c","model":"c-1","usage":{"prompt_tokens":5,"completion_tokens":3,"total_tokens":8}}`
)

func declare(path, shape string) types.ProviderInferencePath {
	return types.ProviderInferencePath{Path: path, Shape: shape}
}

// declaredProxy is unparsedMeterProxy with the gateway's declared routes compiled in.
func declaredProxy(paths ...types.ProviderInferencePath) (*Proxy, *bytes.Buffer) {
	p, buf := unparsedMeterProxy()
	p.inferencePaths = compileInferencePaths(map[string][]types.ProviderInferencePath{declaredGateway: paths})
	return p, buf
}

// meterDeclared runs one answer through meterUsage as the forward does, reads it to its end, and returns the
// usage rows. The relay must be the answer, byte for byte.
func meterDeclared(t *testing.T, p *Proxy, buf *bytes.Buffer, host string, port int, path string, brokered bool, answer string) []egress.DecisionLog {
	t.Helper()
	r := withRouteShape(httptest.NewRequest(http.MethodPost, llmAnthropicPrefix+"v1/x", nil), shapeAnthropic)
	resp := &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(answer))}
	p.meterUsage(r, host, port, path, brokered, resp, "")
	if got, _ := io.ReadAll(resp.Body); string(got) != answer {
		t.Fatalf("relay = %q, want the answer unchanged", got)
	}
	_ = resp.Body.Close()
	return usageRows(t, buf)
}

func wantCounted(t *testing.T, rows []egress.DecisionLog, in, out int64) {
	t.Helper()
	if len(rows) != 1 {
		t.Fatalf("%d usage rows, want 1: %+v", len(rows), rows)
	}
	if u := rows[0].Usage; u == nil || u.State != "counted" || u.Input != in || u.Output != out {
		t.Fatalf("usage = %+v, want counted %d in %d out", u, in, out)
	}
}

// A declared route is counted from its answer in the declared shape.
func TestInferencePaths_DeclaredRouteIsCounted(t *testing.T) {
	p, buf := declaredProxy(declare(declaredPath, "anthropic_messages"))
	wantCounted(t, meterDeclared(t, p, buf, "gw.test", 443, declaredCall, true, anthropicAnswer), 11, 7)

	p, buf = declaredProxy(declare(declaredPath, "openai_chat"))
	wantCounted(t, meterDeclared(t, p, buf, "gw.test", 443, declaredCall, true, chatAnswer), 5, 3)
}

// A path the declaration does not match is still the brokered lane's unknown_shape.
func TestInferencePaths_NoMatchStaysUnknown(t *testing.T) {
	for _, path := range []string{"/inference/deployments/x/other", "/inference/deployments/x/infer/more", "/inference/deployments//infer", "/inference/deployments/../infer"} {
		p, buf := declaredProxy(declare(declaredPath, "anthropic_messages"))
		rows := meterDeclared(t, p, buf, "gw.test", 443, path, true, anthropicAnswer)
		if len(rows) != 1 || rows[0].Usage.State != "uncounted" || rows[0].Usage.Reason != "unknown_shape" {
			t.Errorf("%s: rows = %+v, want one uncounted unknown_shape", path, rows)
		}
	}
}

// A declaration is for its provider's host and port only.
func TestInferencePaths_OtherHostOrPortIgnored(t *testing.T) {
	for _, tc := range []struct {
		host string
		port int
	}{{"other.test", 443}, {"gw.test", 8443}, {"sub.gw.test", 443}} {
		p, buf := declaredProxy(declare(declaredPath, "anthropic_messages"))
		if rows := meterDeclared(t, p, buf, tc.host, tc.port, declaredCall, false, anthropicAnswer); len(rows) != 0 {
			t.Errorf("%s:%d: %d usage rows, want none for an unbrokered call", tc.host, tc.port, len(rows))
		}
		p, buf = declaredProxy(declare(declaredPath, "anthropic_messages"))
		rows := meterDeclared(t, p, buf, tc.host, tc.port, declaredCall, true, anthropicAnswer)
		if len(rows) != 1 || rows[0].Usage.State != "uncounted" || rows[0].Usage.Reason != "unknown_shape" {
			t.Errorf("%s:%d: rows = %+v, want the lane's own unknown_shape", tc.host, tc.port, rows)
		}
	}
}

// An operator's declaration beats the built-in parser and the not-billed exclusions, on its own host only.
func TestInferencePaths_DeclaredWinsOverBuiltIn(t *testing.T) {
	p, buf := declaredProxy(declare("/v1/messages", "openai_chat"), declare("/x/{kind}/files", "anthropic_messages"))
	r := withRouteShape(httptest.NewRequest(http.MethodPost, "https://gw.test/v1/messages", nil), shapeAnthropic)
	resp := &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(chatAnswer))}
	p.meterUsage(r, "gw.test", 443, "/v1/messages", true, resp, "")
	_, _ = io.Copy(io.Discard, resp.Body)
	wantCounted(t, usageRows(t, buf), 5, 3)

	buf.Reset()
	wantCounted(t, meterDeclared(t, p, buf, "gw.test", 443, "/x/y/files", true, anthropicAnswer), 11, 7)

	// The same not-billed path off the declared host is still not recorded.
	buf.Reset()
	if rows := meterDeclared(t, p, buf, "other.test", 443, "/x/y/files", true, anthropicAnswer); len(rows) != 0 {
		t.Fatalf("%d usage rows for a not-billed route off the declared host, want none", len(rows))
	}
}

// Declared routes apply on every metered lane: a terminated gateway the agent calls directly counts too.
func TestInferencePaths_DirectCallOnTerminatedGateway(t *testing.T) {
	p, buf := declaredProxy(declare(declaredPath, "anthropic_messages"))
	wantCounted(t, meterDeclared(t, p, buf, "gw.test", 443, declaredCall, false, anthropicAnswer), 11, 7)
}

// Admission and the answer agree for a declared route: it reserves a usage row exactly when it can emit one.
func TestInferencePaths_AdmissionAgreesWithTheAnswer(t *testing.T) {
	p, _ := declaredProxy(declare(declaredPath, "anthropic_messages"))
	for _, tc := range []struct {
		name, method, mitm string
		port               int
		want               usageKind
	}{
		{"declared route", http.MethodPost, "gw.test", 443, usageParsed},
		{"declared path on another port", http.MethodPost, "gw.test", 8443, usageNone},
		{"declared path on another host", http.MethodPost, "other.test", 443, usageNone},
		{"a GET", http.MethodGet, "gw.test", 443, usageNone},
	} {
		r := httptest.NewRequest(tc.method, "https://"+tc.mitm+declaredCall, nil)
		host, port, path, brokered := p.usageTargetAtAdmission(r, tc.mitm, tc.port)
		_, _, atAdmission := p.usagePlan(r, host, port, path, brokered)
		_, _, atAnswer := p.usagePlan(r, tc.mitm, tc.port, declaredCall, false)
		if atAdmission != tc.want || atAnswer != tc.want {
			t.Errorf("%s: admission %v, answer %v, want %v", tc.name, atAdmission, atAnswer, tc.want)
		}
	}
}

// Without a declaration, metering is the built-in rules alone.
func TestInferencePaths_NoDeclarationChangesNothing(t *testing.T) {
	p := newProxy(Options{RunID: uuid.New()})
	p.sink = &decisionSink{out: &bytes.Buffer{}, ch: make(chan queuedDecision, 8)}
	r := httptest.NewRequest(http.MethodPost, "https://gw.test"+declaredCall, nil)
	if _, _, k := p.usagePlan(r, "gw.test", 443, declaredCall, false); k != usageNone {
		t.Fatalf("kind = %v, want none", k)
	}
	if _, _, k := p.usagePlan(r, "gw.test", 443, declaredCall, true); k != usageUnparsed {
		t.Fatalf("kind = %v, want unparsed", k)
	}
}

func TestInferenceRoutes_Match(t *testing.T) {
	routes := compileInferencePaths(map[string][]types.ProviderInferencePath{
		declaredGateway: {declare(declaredPath, "anthropic_messages"), declare("/v1/chat/{m}/go", "openai_chat")},
	})
	for _, tc := range []struct {
		path string
		want string // "" = no match
	}{
		{declaredCall, "anthropic_messages"},
		{declaredCall + "/", "anthropic_messages"},
		{"/v1/chat/m-1/go", "openai_chat"},
		{"/Inference/deployments/x/infer", ""}, // literals are case-sensitive
		{"/inference/deployments/x/infer//", ""},
		{"/inference/deployments//infer", ""},
		{"/inference/deployments/./infer", ""},
		{"/inference/deployments/x/infer/y", ""},
		{"/inference/deployments/infer", ""},
		{"inference/deployments/x/infer", ""},
		{"", ""},
		{"/", ""},
	} {
		shape, ok := routes.match("gw.test", 443, tc.path)
		if got := string(shape); ok != (tc.want != "") || got != tc.want {
			t.Errorf("%q: shape %q ok=%v, want %q", tc.path, got, ok, tc.want)
		}
	}
	if _, ok := routes.match("GW.TEST", 443, declaredCall); !ok {
		t.Error("the host is compared case-insensitively")
	}
	var none inferenceRoutes
	if _, ok := none.match("gw.test", 443, declaredCall); ok {
		t.Error("no declarations matched")
	}
}

func TestConfig_InferencePathsValidation(t *testing.T) {
	ok := declare(declaredPath, "anthropic_messages")
	for _, tc := range []struct {
		name  string
		paths map[string][]types.ProviderInferencePath
		want  string // "" = accepted
	}{
		{"accepted", map[string][]types.ProviderInferencePath{declaredGateway: {ok}}, ""},
		{"a key that is not a URL", map[string][]types.ProviderInferencePath{"gw.test": {ok}}, "want an http:// or https:// address"},
		{"an empty list", map[string][]types.ProviderInferencePath{declaredGateway: {}}, "must list at least one path"},
		{"a bad shape", map[string][]types.ProviderInferencePath{declaredGateway: {declare("/a/infer", "bedrock_invoke")}}, "is not one of"},
		{"a placeholder last", map[string][]types.ProviderInferencePath{declaredGateway: {declare("/a/{x}", "ollama")}}, "the last segment must be a literal"},
		{"overlap", map[string][]types.ProviderInferencePath{declaredGateway: {declare("/a/{x}/i", "ollama"), declare("/a/b/i", "ollama")}}, "matches the same paths as"},
	} {
		err := (&Config{InferencePaths: tc.paths}).validateInferencePaths()
		switch {
		case tc.want == "" && err != nil:
			t.Errorf("%s: %v", tc.name, err)
		case tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)):
			t.Errorf("%s: err = %v, want one containing %q", tc.name, err, tc.want)
		}
	}
}

// Two keys naming one host and port are refused, as for provider_models.
func TestConfig_InferencePathsHostKeyCollision(t *testing.T) {
	ok := declare(declaredPath, "anthropic_messages")
	err := (&Config{InferencePaths: map[string][]types.ProviderInferencePath{
		"https://gw.test/a": {ok}, "https://gw.test:443/b": {ok},
	}}).refuseHostKeyCollisions()
	if err == nil || !strings.Contains(err.Error(), "inference_paths") || !strings.Contains(err.Error(), "keep one") {
		t.Fatalf("err = %v, want an inference_paths host and port collision", err)
	}
}
