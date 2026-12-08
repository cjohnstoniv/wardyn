// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package proxy

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/egress"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

const (
	budgetBedrockHost = "bedrock-runtime.us-east-1.amazonaws.com"
	budgetAnthropic   = `{"type":"message","model":"claude-x","usage":{"input_tokens":70,"output_tokens":50}}`
	budgetMsgBody     = `{"model":"claude-x","messages":[]}`
)

type budgetClock struct{ t time.Time }

func (c *budgetClock) now() time.Time { return c.t }

// budgetRig is a proxy with a model budget in front of a TLS upstream that answers h.
type budgetRig struct {
	p     *Proxy
	buf   *bytes.Buffer
	hits  *atomic.Int32
	clock *budgetClock
	up    *httptest.Server
}

func newBudgetRig(t *testing.T, b *ModelBudgetConfig, h http.HandlerFunc) *budgetRig {
	t.Helper()
	return newBudgetRigWith(t, b, h, nil)
}

// newBudgetRigWith is newBudgetRig with mut applied to the proxy's options first.
func newBudgetRigWith(t *testing.T, b *ModelBudgetConfig, h http.HandlerFunc, mut func(*Options)) *budgetRig {
	t.Helper()
	hits := &atomic.Int32{}
	up := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		_, _ = io.Copy(io.Discard, r.Body)
		h(w, r)
	}))
	t.Cleanup(up.Close)
	buf := &bytes.Buffer{}
	o := Options{RunID: uuid.New(), MITMLLM: true, CA: fakeCA(t), Resolver: publicResolver{},
		Dial: redirectDial(upstreamAddr(up)), TLSClientConfig: testInsecureTLSConfig,
		Sink:   &decisionSink{out: buf, ch: make(chan queuedDecision, 64)},
		Policy: CompilePolicy(types.RunPolicySpec{AllowedDomains: []string{anthropicHost, openaiHost}})}
	if mut != nil {
		mut(&o)
	}
	p := newProxy(o)
	clock := &budgetClock{t: time.Unix(1_000_000, 0)}
	p.budget = newModelBudget(b, clock.now)
	return &budgetRig{p: p, buf: buf, hits: hits, clock: clock, up: up}
}

func answer(body string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, body) }
}

// call sends one POST through the terminated lane.
func (g *budgetRig) call(w http.ResponseWriter, host, path, body string) {
	g.p.serveMITMRequest(w, httptest.NewRequest(http.MethodPost, "https://"+host+path, strings.NewReader(body)), host, 443)
}

func (g *budgetRig) post(host, path, body string) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	g.call(rec, host, path, body)
	return rec
}

// denies is the budget's deny rows.
func (g *budgetRig) denies(t *testing.T) []egress.DecisionLog { return budgetDenies(t, g.buf) }

func budgetDenies(t *testing.T, buf *bytes.Buffer) []egress.DecisionLog {
	t.Helper()
	var out []egress.DecisionLog
	for _, line := range strings.Split(strings.TrimSpace(buf.String()), "\n") {
		var d egress.DecisionLog
		if line != "" && json.Unmarshal([]byte(line), &d) == nil && d.RuleSource == ruleSourceModelBudget {
			out = append(out, d)
		}
	}
	return out
}

// wantRefused checks a refusal: its status, reason header, error type and the cause its deny row carries.
func (g *budgetRig) wantRefused(t *testing.T, rec *httptest.ResponseRecorder, status int, reason, errType, cause string) {
	t.Helper()
	if rec.Code != status || rec.Header().Get(egressHeaderWardynReason) != reason || !strings.Contains(rec.Body.String(), `"`+errType+`"`) {
		t.Fatalf("status %d reason %q body %s, want %d %s %s", rec.Code, rec.Header().Get(egressHeaderWardynReason), rec.Body.String(), status, reason, errType)
	}
	rows := g.denies(t)
	if len(rows) == 0 || rows[len(rows)-1].Cause != cause || rows[len(rows)-1].Decision != egress.Deny {
		t.Fatalf("deny rows %+v, want a deny with cause %q", rows, cause)
	}
}

func TestModelBudgetExhausts(t *testing.T) {
	g := newBudgetRig(t, &ModelBudgetConfig{MaxTokens: 100}, answer(budgetAnthropic))
	if rec := g.post(anthropicHost, "/v1/messages", budgetMsgBody); rec.Code != http.StatusOK {
		t.Fatalf("first call: status %d body %s", rec.Code, rec.Body.String())
	}
	if g.p.budget.spent != 120 {
		t.Fatalf("spent = %d, want 120", g.p.budget.spent)
	}
	rec := g.post(anthropicHost, "/v1/messages", budgetMsgBody)
	g.wantRefused(t, rec, http.StatusForbidden, reasonBudgetExhausted, "permission_error", budgetExhaustedCause)
	if rows := g.denies(t); rows[len(rows)-1].RuleSource != "brokered:model-budget" {
		t.Fatalf("rule source %q", rows[len(rows)-1].RuleSource)
	}
	if g.hits.Load() != 1 {
		t.Fatalf("upstream hits = %d, want 1: the refused call must not reach it", g.hits.Load())
	}
}

func TestModelBudgetNoMidStreamCut(t *testing.T) {
	sse := usageFixture(t, "anthropic_stream.sse")
	g := newBudgetRig(t, &ModelBudgetConfig{MaxTokens: 10}, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write(sse)
	})
	rec := g.post(anthropicHost, "/v1/messages", `{"model":"claude-x","stream":true,"messages":[]}`)
	if rec.Code != http.StatusOK || !bytes.Equal(rec.Body.Bytes(), sse) {
		t.Fatalf("the streamed answer must relay whole: status %d, %d of %d bytes", rec.Code, rec.Body.Len(), len(sse))
	}
	g.wantRefused(t, g.post(anthropicHost, "/v1/messages", budgetMsgBody), http.StatusForbidden, reasonBudgetExhausted, "permission_error", budgetExhaustedCause)
}

// cutAfter answers with the first n bytes of an event stream and then drops the connection, as a provider
// that cuts a stream does.
func cutAfter(sse []byte, n int) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write(sse[:n])
		w.(http.Flusher).Flush()
		panic(http.ErrAbortHandler)
	}
}

func TestModelBudgetUncountedExhausts(t *testing.T) {
	anth := usageFixture(t, "anthropic_stream.sse")
	chat := usageFixture(t, "openai_chat_stream_usage.sse")
	for _, tc := range []struct {
		name        string
		host, path  string
		body        string
		upstream    http.HandlerFunc
		state, why  string
		wantRelayed int // 0 = not checked
	}{
		{"openai chat stream cut before its usage chunk", openaiHost, "/v1/chat/completions",
			`{"model":"m","stream":true,"stream_options":{"include_usage":true}}`,
			cutAfter(chat, bytes.LastIndex(chat, []byte("data: ["))/2), "uncounted", "parse_error", 0},
		{"anthropic stream cut after message_start", anthropicHost, "/v1/messages",
			`{"model":"claude-x","stream":true,"messages":[]}`,
			cutAfter(anth, bytes.Index(anth, []byte("event: content_block_stop"))), "partial", "stream_cut", 0},
		{"an answer that cannot be decoded", anthropicHost, "/v1/messages", budgetMsgBody,
			func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Encoding", "br")
				_, _ = io.WriteString(w, budgetAnthropic)
			}, "uncounted", "undecodable", len(budgetAnthropic)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, tokens := range []bool{true, false} {
				cfg := &ModelBudgetConfig{RequestsPerMinute: 1000}
				if tokens {
					cfg = &ModelBudgetConfig{MaxTokens: 1_000_000}
				}
				g := newBudgetRig(t, cfg, tc.upstream)
				rec := g.post(tc.host, tc.path, tc.body)
				if tc.wantRelayed > 0 && rec.Body.Len() != tc.wantRelayed {
					t.Fatalf("relayed %d bytes, want the whole answer (%d)", rec.Body.Len(), tc.wantRelayed)
				}
				rows := usageRows(t, g.buf)
				if len(rows) != 1 || rows[0].Usage.State == "counted" || (tc.state != "" && (rows[0].Usage.State != tc.state || rows[0].Usage.Reason != tc.why)) {
					t.Fatalf("tokens=%v: usage rows %d %+v, want one uncounted or partial row (%s %s)", tokens, len(rows), rows[0].Usage, tc.state, tc.why)
				}
				next := g.post(tc.host, tc.path, tc.body)
				if tokens {
					g.wantRefused(t, next, http.StatusForbidden, reasonBudgetExhausted, "permission_error", budgetUncountedEarlierCause)
				} else if next.Code == http.StatusForbidden || next.Code == http.StatusTooManyRequests {
					t.Fatalf("a rate-only budget exhausted nothing, but the next call got %d %s", next.Code, next.Body.String())
				}
			}
		})
	}
}

func TestModelBudgetRate(t *testing.T) {
	g := newBudgetRig(t, &ModelBudgetConfig{RequestsPerMinute: 2}, answer(budgetAnthropic))
	for i := 0; i < 2; i++ {
		if rec := g.post(anthropicHost, "/v1/messages", budgetMsgBody); rec.Code != http.StatusOK {
			t.Fatalf("call %d: status %d body %s", i, rec.Code, rec.Body.String())
		}
	}
	rec := g.post(anthropicHost, "/v1/messages", budgetMsgBody)
	g.wantRefused(t, rec, http.StatusTooManyRequests, reasonBudgetRateLimited, "rate_limit_error", budgetRateCause)
	if n, err := strconv.Atoi(rec.Header().Get("Retry-After")); err != nil || n < 1 {
		t.Fatalf("Retry-After = %q, want whole seconds >= 1", rec.Header().Get("Retry-After"))
	}
	// Reads are never counted.
	get := httptest.NewRecorder()
	g.p.serveMITMRequest(get, httptest.NewRequest(http.MethodGet, "https://"+anthropicHost+"/v1/models", nil), anthropicHost, 443)
	if get.Code != http.StatusOK {
		t.Fatalf("GET /v1/models: status %d body %s", get.Code, get.Body.String())
	}
	g.clock.t = g.clock.t.Add(31 * time.Second) // one call per 30 s
	if rec := g.post(anthropicHost, "/v1/messages", budgetMsgBody); rec.Code != http.StatusOK {
		t.Fatalf("after the refill: status %d body %s", rec.Code, rec.Body.String())
	}
	// OpenAI's own error shape.
	o := newBudgetRig(t, &ModelBudgetConfig{RequestsPerMinute: 1}, answer(`{}`))
	o.post(openaiHost, "/v1/chat/completions", `{"model":"m"}`)
	rec = o.post(openaiHost, "/v1/chat/completions", `{"model":"m"}`)
	o.wantRefused(t, rec, http.StatusTooManyRequests, reasonBudgetRateLimited, "rate_limit_error", budgetRateCause)
	if !strings.Contains(rec.Body.String(), `"code":"`+reasonBudgetRateLimited+`"`) {
		t.Fatalf("OpenAI body %s lacks the code", rec.Body.String())
	}
}

// budgetProxy is a proxy with a sink that takes usage and the budget b, for the gate alone.
func budgetProxy(b *ModelBudgetConfig) (*Proxy, *bytes.Buffer, *budgetClock) {
	buf := &bytes.Buffer{}
	p := newProxy(Options{RunID: uuid.New(), Sink: &decisionSink{out: buf, ch: make(chan queuedDecision, 64)}, Resolver: publicResolver{},
		Policy: CompilePolicy(types.RunPolicySpec{AllowedDomains: []string{anthropicHost, openaiHost, budgetBedrockHost, "files.example.com"}})})
	clock := &budgetClock{t: time.Unix(1_000_000, 0)}
	p.budget = newModelBudget(b, clock.now)
	return p, buf, clock
}

// gate runs the budget's gate on a request to host and returns the status it answered, or 0 for a pass.
func gate(t *testing.T, p *Proxy, buf *bytes.Buffer, lane budgetLane, host, method, target, body string, hdr map[string]string) (int, string) {
	t.Helper()
	var r *http.Request
	if strings.HasPrefix(target, "/wardyn/") {
		r = mustLocalReq(t, method, target, strings.NewReader(body))
	} else {
		r = httptest.NewRequest(method, "https://"+host+target, strings.NewReader(body))
	}
	for k, v := range hdr {
		r.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	release, refused := p.modelBudgetRefused(rec, r, host, 443, lane)
	release()
	if !refused {
		return 0, ""
	}
	rows := budgetDenies(t, buf)
	if len(rows) == 0 {
		t.Fatalf("%s %s refused with no deny row (status %d)", method, target, rec.Code)
	}
	return rec.Code, rows[len(rows)-1].Cause
}

func TestModelBudgetRefusesUncountable(t *testing.T) {
	const (
		anthBrokered = "/wardyn/llm/anthropic/v1/"
		oaiBrokered  = "/wardyn/llm/openai/v1/"
	)
	include := `{"model":"m","stream":true,"stream_options":{"include_usage":true}}`
	for _, tc := range []struct {
		name, host, method, target, body string
		lane                             budgetLane
		hdr                              map[string]string
		cause                            string // "" = passes
	}{
		{"unknown shape", anthropicHost, "POST", anthBrokered + "embeddings", `{}`, laneBrokered, nil, budgetUncountedCause},
		{"chat stream without include_usage", openaiHost, "POST", oaiBrokered + "chat/completions", `{"model":"m","stream":true}`, laneBrokered, nil, budgetStreamCause},
		{"chat body not JSON", openaiHost, "POST", oaiBrokered + "chat/completions", `not json`, laneBrokered, nil, budgetUncountedCause},
		{"responses in the background", openaiHost, "POST", oaiBrokered + "responses", `{"model":"m","background":true}`, laneBrokered, nil, budgetUncountedCause},
		{"anthropic batch create", anthropicHost, "POST", anthBrokered + "messages/batches", `{}`, laneBrokered, nil, budgetUncountedCause},
		{"openai batch create", openaiHost, "POST", oaiBrokered + "batches", `{}`, laneBrokered, nil, budgetUncountedCause},
		{"openai file upload", openaiHost, "POST", oaiBrokered + "files", `x`, laneBrokered, nil, budgetUncountedCause},
		{"openai uploads part", openaiHost, "POST", oaiBrokered + "uploads/up_1/parts", `x`, laneBrokered, nil, budgetUncountedCause},
		{"terminated batch create", anthropicHost, "POST", "/v1/messages/batches", `{}`, laneTerminated, nil, budgetUncountedCause},
		{"bedrock async-invoke", budgetBedrockHost, "POST", "/async-invoke", `{}`, laneTerminated, nil, budgetUncountedCause},
		{"upgrade to a model host", anthropicHost, "GET", "/v1/messages", ``, laneTerminated, map[string]string{"Upgrade": "websocket"}, budgetUncountedCause},
		{"chat stream with include_usage", openaiHost, "POST", oaiBrokered + "chat/completions", include, laneBrokered, nil, ""},
		{"responses without background", openaiHost, "POST", oaiBrokered + "responses", `{"model":"m","background":false}`, laneBrokered, nil, ""},
		{"count_tokens", anthropicHost, "POST", anthBrokered + "messages/count_tokens", `{}`, laneBrokered, nil, ""},
		{"a counted message", anthropicHost, "POST", anthBrokered + "messages", budgetMsgBody, laneBrokered, nil, ""},
		{"terminated chat with include_usage", openaiHost, "POST", "/v1/chat/completions", include, laneTerminated, nil, ""},
		{"a model list read", anthropicHost, "GET", anthBrokered + "models", ``, laneBrokered, nil, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, buf, _ := budgetProxy(&ModelBudgetConfig{MaxTokens: 1000})
			status, cause := gate(t, p, buf, tc.lane, tc.host, tc.method, tc.target, tc.body, tc.hdr)
			if tc.cause == "" && status != 0 {
				t.Fatalf("refused %d (%s), want a pass", status, cause)
			}
			if tc.cause != "" && (status != http.StatusForbidden || cause != tc.cause) {
				t.Fatalf("status %d cause %q, want 403 %q", status, cause, tc.cause)
			}
		})
	}
}

func TestModelBudgetAWSShapes(t *testing.T) {
	p, buf, clock := budgetProxy(&ModelBudgetConfig{MaxTokens: 100, RequestsPerMinute: 1})
	call := func() *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		r := httptest.NewRequest(http.MethodPost, "https://"+budgetBedrockHost+"/model/m/invoke", strings.NewReader(`{}`))
		_, _ = p.modelBudgetRefused(rec, r, budgetBedrockHost, 443, laneTerminated)
		return rec
	}
	if rec := call(); rec.Code != http.StatusOK { // the recorder's default: the gate let it through
		t.Fatalf("first call refused: %d %s", rec.Code, rec.Body.String())
	}
	rec := call()
	if rec.Code != http.StatusTooManyRequests || !strings.Contains(rec.Body.String(), "ThrottlingException") {
		t.Fatalf("over the rate: %d %s, want 429 ThrottlingException", rec.Code, rec.Body.String())
	}
	p.budget.spent = 100
	clock.t = clock.t.Add(2 * time.Minute)
	rec = call()
	if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), "AccessDeniedException") || rec.Header().Get(egressHeaderWardynReason) != reasonBudgetExhausted {
		t.Fatalf("out of tokens: %d %s, want 403 AccessDeniedException", rec.Code, rec.Body.String())
	}
	if len(budgetDenies(t, buf)) != 2 {
		t.Fatalf("deny rows = %d, want 2", len(budgetDenies(t, buf)))
	}
}

func TestModelBudgetMeterOff(t *testing.T) {
	p, buf, _ := budgetProxy(&ModelBudgetConfig{MaxTokens: 1000})
	p.meterOff = true
	if status, cause := gate(t, p, buf, laneTerminated, anthropicHost, "POST", "/v1/messages", budgetMsgBody, nil); status != http.StatusForbidden || cause != budgetMeterOffCause {
		t.Fatalf("a model POST: %d %q, want 403 %q", status, cause, budgetMeterOffCause)
	}
	// A host that is no model host but whose path a parser reads is a model call all the same.
	if status, _ := gate(t, p, buf, laneTerminated, "files.example.com", "POST", "/v1/messages", budgetMsgBody, nil); status != http.StatusForbidden {
		t.Fatalf("a parsed path on another host: %d, want 403", status)
	}
	r, buf, _ := budgetProxy(&ModelBudgetConfig{RequestsPerMinute: 1})
	r.meterOff = true
	if status, _ := gate(t, r, buf, laneTerminated, anthropicHost, "POST", "/v1/messages", budgetMsgBody, nil); status != 0 {
		t.Fatalf("a rate-only budget refused a model POST: %d", status)
	}
	if status, _ := gate(t, r, buf, laneTerminated, anthropicHost, "POST", "/v1/messages", budgetMsgBody, nil); status != http.StatusTooManyRequests {
		t.Fatalf("the second POST was not counted: %d", status)
	}
}

func TestModelBudgetUnmeteredLanes(t *testing.T) {
	p, buf, _ := budgetProxy(&ModelBudgetConfig{MaxTokens: 1000})
	if status, cause := gate(t, p, buf, laneUnmetered, anthropicHost, "POST", "/v1/messages", budgetMsgBody, nil); status != http.StatusForbidden || cause != budgetLaneCause {
		t.Fatalf("token budget: %d %q, want 403 %q", status, cause, budgetLaneCause)
	}
	r, buf, _ := budgetProxy(&ModelBudgetConfig{RequestsPerMinute: 1})
	if status, _ := gate(t, r, buf, laneUnmetered, anthropicHost, "POST", "/v1/messages", budgetMsgBody, nil); status != 0 {
		t.Fatalf("rate-only budget refused the first call: %d", status)
	}
	if status, _ := gate(t, r, buf, laneUnmetered, openaiHost, "POST", "/v1/chat/completions", `{}`, nil); status != http.StatusTooManyRequests {
		t.Fatalf("the unmetered lane's call was not counted toward the rate: %d", status)
	}
}

func TestModelBudgetTerminatedNonModelHost(t *testing.T) {
	p, buf, _ := budgetProxy(&ModelBudgetConfig{MaxTokens: 1000})
	if status, cause := gate(t, p, buf, laneTerminated, "files.example.com", "POST", "/v1/messages", budgetMsgBody, nil); status != http.StatusForbidden || cause != budgetLaneCause {
		t.Fatalf("%d %q, want 403 %q", status, cause, budgetLaneCause)
	}
	if status, _ := gate(t, p, buf, laneTerminated, "files.example.com", "POST", "/upload", `x`, nil); status != 0 {
		t.Fatalf("a call that is no model call was refused: %d", status)
	}
}

func TestModelBudgetOpaqueTunnel(t *testing.T) {
	for _, tc := range []struct {
		budget  *ModelBudgetConfig
		refused bool
	}{{&ModelBudgetConfig{MaxTokens: 5}, true}, {&ModelBudgetConfig{RequestsPerMinute: 5}, true}, {nil, false}} {
		for _, host := range []string{anthropicHost, openaiHost, budgetBedrockHost} {
			p, buf, _ := budgetProxy(tc.budget)
			rec := httptest.NewRecorder()
			p.handleConnect(rec, httptest.NewRequest(http.MethodConnect, host+":443", nil))
			if tc.refused {
				rows := budgetDenies(t, buf)
				if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), opaqueBudgetTunnelCause) ||
					rec.Header().Get(egressHeaderReason) != ruleSourceModelBudget || len(rows) != 1 || rows[0].Cause != opaqueBudgetTunnelCause {
					t.Fatalf("%s: status %d reason %q body %q rows %+v, want the tunnel refused", host, rec.Code, rec.Header().Get(egressHeaderReason), rec.Body.String(), rows)
				}
			} else if rec.Code != http.StatusInternalServerError || !strings.Contains(rec.Body.String(), "hijacking unsupported") {
				t.Fatalf("%s: no budget: status %d body %q, want the tunnel code reached", host, rec.Code, rec.Body.String())
			}
		}
	}
}

func TestModelBudgetSeed(t *testing.T) {
	for _, spent := range []int64{100, 150} {
		p, buf, _ := budgetProxy(&ModelBudgetConfig{MaxTokens: 100, SpentTokens: spent})
		if status, cause := gate(t, p, buf, laneTerminated, anthropicHost, "POST", "/v1/messages", budgetMsgBody, nil); status != http.StatusForbidden || cause != budgetExhaustedCause {
			t.Fatalf("spent %d of 100: %d %q, want 403 %q", spent, status, cause, budgetExhaustedCause)
		}
	}
	p, buf, _ := budgetProxy(&ModelBudgetConfig{MaxTokens: 100, SpentTokens: 99})
	if status, _ := gate(t, p, buf, laneTerminated, anthropicHost, "POST", "/v1/messages", budgetMsgBody, nil); status != 0 {
		t.Fatalf("99 of 100 spent refused the call: %d", status)
	}
}

func TestModelBudgetConfigValidation(t *testing.T) {
	for _, tc := range []struct {
		budget map[string]any
		ok     bool
	}{
		{map[string]any{"max_tokens": 5}, true},
		{map[string]any{"requests_per_minute": 5, "spent_tokens": 3}, true},
		{map[string]any{}, false},
		{map[string]any{"spent_tokens": 3}, false},
		{map[string]any{"max_tokens": -1, "requests_per_minute": 5}, false},
		{map[string]any{"max_tokens": 5, "requests_per_minute": -1}, false},
		{map[string]any{"max_tokens": 5, "spent_tokens": -1}, false},
	} {
		cfg, err := LoadConfigBytes(baseConfigJSON(t, map[string]any{"model_budget": tc.budget}))
		if (err == nil) != tc.ok {
			t.Errorf("model_budget %v: err = %v, want ok=%v", tc.budget, err, tc.ok)
		}
		if err == nil && cfg.ModelBudget == nil {
			t.Errorf("model_budget %v loaded as nil", tc.budget)
		}
	}
	if cfg, err := LoadConfigBytes(baseConfigJSON(t, nil)); err != nil || cfg.ModelBudget != nil {
		t.Fatalf("no model_budget: err = %v, budget = %+v", err, cfg.ModelBudget)
	}
}

// A call the gate admitted whose answer the meter then skips (the runner stopped taking usage rows, or the call's
// admission reserved none) is never charged, so it ends the token budget as any answer that cannot be counted does. A
// failed answer used nothing and ends nothing, and a rate-only budget has nothing to end.
func TestModelBudgetAdmittedButNeverCharged(t *testing.T) {
	for _, tc := range []struct {
		name   string
		sink   func() *decisionSink
		status int
		budget *ModelBudgetConfig
		ends   bool
	}{
		{"the sink stopped taking usage", func() *decisionSink { return &decisionSink{remote: &remoteSink{}} }, 200, &ModelBudgetConfig{MaxTokens: 1000}, true},
		{"the admission reserved no row", func() *decisionSink {
			s := &decisionSink{remote: &remoteSink{}}
			s.remote.usage.Store(true)
			return s
		}, 200, &ModelBudgetConfig{MaxTokens: 1000}, true},
		{"the answer failed", func() *decisionSink { return &decisionSink{remote: &remoteSink{}} }, 500, &ModelBudgetConfig{MaxTokens: 1000}, false},
		{"a rate-only budget", func() *decisionSink { return &decisionSink{remote: &remoteSink{}} }, 200, &ModelBudgetConfig{RequestsPerMinute: 5}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, _, _ := budgetProxy(tc.budget)
			p.sink = tc.sink()
			r := httptest.NewRequest(http.MethodPost, "https://"+anthropicHost+"/v1/messages", strings.NewReader(budgetMsgBody))
			resp := &http.Response{StatusCode: tc.status, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(budgetAnthropic))}
			p.meterUsage(r, anthropicHost, 443, "/v1/messages", false, resp, "")
			done, cause := p.budget.exhausted()
			if done != tc.ends || (tc.ends && cause != budgetUncountedEarlierCause) {
				t.Fatalf("exhausted = %v (%q), want %v", done, cause, tc.ends)
			}
		})
	}
}

// The gate reads a chat or Responses body's stream, stream_options and background keys exactly: a different case of
// one, or one given twice, is a body a server may read the other way, so it is refused as uncountable.
func TestModelBudgetBodyKeysAreExact(t *testing.T) {
	const (
		chat      = "/wardyn/llm/openai/v1/chat/completions"
		responses = "/wardyn/llm/openai/v1/responses"
	)
	for _, tc := range []struct {
		name, target, body, cause string // cause "" passes
	}{
		{"background true beside Background false", responses, `{"model":"m","background":true,"Background":false}`, budgetUncountedCause},
		{"Background alone", responses, `{"model":"m","Background":true}`, budgetUncountedCause},
		{"background twice", responses, `{"model":"m","background":false,"background":true}`, budgetUncountedCause},
		{"stream true beside Stream false", chat, `{"model":"m","stream":true,"Stream":false}`, budgetUncountedCause},
		{"a case variant of stream_options", chat, `{"model":"m","stream":true,"Stream_Options":{"include_usage":true}}`, budgetUncountedCause},
		{"include_usage twice", chat, `{"model":"m","stream":true,"stream_options":{"include_usage":true,"Include_Usage":false}}`, budgetUncountedCause},
		{"stream that is not a boolean", chat, `{"model":"m","stream":"yes"}`, budgetUncountedCause},
		{"a body that is not an object", chat, `[]`, budgetUncountedCause},
		{"exact keys, background false", responses, `{"model":"m","background":false}`, ""},
		{"exact keys, a counted stream", chat, `{"model":"m","stream":true,"stream_options":{"include_usage":true}}`, ""},
		{"no stream", chat, `{"model":"m","stream_options":null}`, ""},
		{"a stream that asks for no usage", chat, `{"model":"m","stream":true,"stream_options":null}`, budgetStreamCause},
		{"another member in a different case", chat, `{"model":"m","Messages":[]}`, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, buf, _ := budgetProxy(&ModelBudgetConfig{MaxTokens: 1000})
			status, cause := gate(t, p, buf, laneBrokered, openaiHost, "POST", tc.target, tc.body, nil)
			if tc.cause == "" && status != 0 {
				t.Fatalf("refused %d (%s), want a pass", status, cause)
			}
			if tc.cause != "" && (status != http.StatusForbidden || cause != tc.cause) {
				t.Fatalf("status %d cause %q, want 403 %q", status, cause, tc.cause)
			}
		})
	}
}

// hangsUp is a client that cancels its request once the first bytes of the answer reach it.
type hangsUp struct {
	*httptest.ResponseRecorder
	cancel context.CancelFunc
}

func (h *hangsUp) Write(b []byte) (int, error) {
	n, err := h.ResponseRecorder.Write(b)
	h.cancel()
	return n, err
}

// A client that hangs up mid-stream leaves an answer without its usage, which ends the token budget as an upstream cut does.
func TestModelBudgetClientCutExhausts(t *testing.T) {
	anth := usageFixture(t, "anthropic_stream.sse")
	g := newBudgetRig(t, &ModelBudgetConfig{MaxTokens: 1_000_000}, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write(anth[:bytes.Index(anth, []byte("event: content_block_stop"))])
		w.(http.Flusher).Flush()
		select {
		case <-r.Context().Done():
		case <-time.After(10 * time.Second):
		}
	})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	req := httptest.NewRequest(http.MethodPost, "https://"+anthropicHost+"/v1/messages", strings.NewReader(`{"model":"claude-x","stream":true,"messages":[]}`)).WithContext(ctx)
	g.p.serveMITMRequest(&hangsUp{ResponseRecorder: httptest.NewRecorder(), cancel: cancel}, req, anthropicHost, 443)
	rows := usageRows(t, g.buf)
	if len(rows) != 1 || rows[0].Usage.State != "partial" || rows[0].Usage.Reason != "stream_cut" {
		t.Fatalf("usage rows %+v, want one partial stream_cut row", rows)
	}
	g.wantRefused(t, g.post(anthropicHost, "/v1/messages", budgetMsgBody), http.StatusForbidden, reasonBudgetExhausted, "permission_error", budgetUncountedEarlierCause)
}

// A call the gate admitted whose request went out in full and that never got an answer to meter ends the token
// budget: the provider may have run it and nothing charged its tokens. A call that never left charges nothing.
func TestModelBudgetUnansweredCall(t *testing.T) {
	t.Run("the upstream resets the connection after reading the body", func(t *testing.T) {
		g := newBudgetRig(t, &ModelBudgetConfig{MaxTokens: 1000}, func(w http.ResponseWriter, _ *http.Request) {
			conn, _, err := w.(http.Hijacker).Hijack()
			if err != nil {
				t.Errorf("hijack: %v", err)
				return
			}
			_ = conn.Close()
		})
		if rec := g.post(anthropicHost, "/v1/messages", budgetMsgBody); rec.Code != http.StatusBadGateway {
			t.Fatalf("status %d, want 502", rec.Code)
		}
		if done, cause := g.p.budget.exhausted(); !done || cause != budgetUncountedEarlierCause {
			t.Fatalf("exhausted = %v (%q), want an ended budget", done, cause)
		}
		g.wantRefused(t, g.post(anthropicHost, "/v1/messages", budgetMsgBody), http.StatusForbidden, reasonBudgetExhausted, "permission_error", budgetUncountedEarlierCause)
	})
	t.Run("the dial fails before anything is sent", func(t *testing.T) {
		g := newBudgetRig(t, &ModelBudgetConfig{MaxTokens: 1000}, answer(budgetAnthropic))
		g.up.Close()
		if rec := g.post(anthropicHost, "/v1/messages", budgetMsgBody); rec.Code != http.StatusBadGateway {
			t.Fatalf("status %d, want 502", rec.Code)
		}
		if done, cause := g.p.budget.exhausted(); done || g.p.budget.spent != 0 {
			t.Fatalf("exhausted = %v (%q) spent %d, want an untouched budget", done, cause, g.p.budget.spent)
		}
		if g.hits.Load() != 0 {
			t.Fatalf("upstream hits = %d, want 0", g.hits.Load())
		}
	})
}
