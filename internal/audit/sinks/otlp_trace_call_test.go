// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package sinks_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/audit"
	"github.com/cjohnstoniv/wardyn/internal/audit/sinks"
	"github.com/cjohnstoniv/wardyn/internal/egress"
	"github.com/cjohnstoniv/wardyn/internal/modelusage"
	"github.com/cjohnstoniv/wardyn/internal/secretmask"
	"github.com/cjohnstoniv/wardyn/internal/tracectx"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

var (
	traceRun   = uuid.MustParse("11111111-2222-3333-4444-555555555555")
	callStart  = time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	callSpanID = "00f067aa0ba902b7"
)

// exported is everything one collector received.
type exported struct {
	spans, logs []map[string]any
	rawSpans    string
	rawLogs     string
}

// exportRows sends evs through a Fanout over an OTLP sink with traces on, set up by pre, and returns what the
// collector got. With no pre it sends them straight to the sink, as a row the fan-out never touched.
func exportRows(t *testing.T, pre func(f *sinks.Fanout), evs ...types.AuditEvent) exported {
	t.Helper()
	rcv := newOTLPReceiver(t, nil)
	sink, cancel, done := startOTLP(t, sinks.OTLPConfig{Endpoint: rcv.srv.URL, BatchSize: len(evs), FlushInterval: "20ms", Traces: true})
	var emitter audit.Sink = sink
	if pre != nil {
		f := sinks.NewFanout(sink)
		pre(f)
		emitter = f
	}
	for _, ev := range evs {
		if err := emitter.Emit(context.Background(), ev); err != nil {
			t.Fatalf("Emit: %v", err)
		}
	}
	waitThenSettle(t, 60*time.Millisecond, func() bool { return rcv.count() >= 2 })
	cancel()
	<-done
	var out exported
	for i := 0; i < rcv.count(); i++ {
		req := rcv.get(i)
		var body map[string]any
		if err := json.Unmarshal(req.body, &body); err != nil {
			t.Fatalf("request %d is not JSON: %v", i, err)
		}
		switch req.path {
		case "/v1/logs":
			out.rawLogs += string(req.body)
			out.logs = append(out.logs, allOf(body, "resourceLogs", "scopeLogs", "logRecords")...)
		case "/v1/traces":
			out.rawSpans += string(req.body)
			out.spans = append(out.spans, allOf(body, "resourceSpans", "scopeSpans", "spans")...)
		}
	}
	return out
}

func allOf(body map[string]any, a, b, c string) []map[string]any {
	var out []map[string]any
	for _, r := range body[a].([]any) {
		for _, s := range r.(map[string]any)[b].([]any) {
			for _, x := range s.(map[string]any)[c].([]any) {
				out = append(out, x.(map[string]any))
			}
		}
	}
	return out
}

// traced sets up the fan-out so every run's trace id is minted.
func traced(f *sinks.Fanout) { f.EnrichTraces(lookupOf(minted, true, nil)) }

func spanNamed(t *testing.T, x exported, name string) map[string]any {
	t.Helper()
	for _, s := range x.spans {
		if s["name"] == name {
			return s
		}
	}
	t.Fatalf("no span named %q among %d", name, len(x.spans))
	return nil
}

// attrVal is the value object of a span's attribute, nil when absent.
func attrVal(sp map[string]any, key string) map[string]any {
	for _, a := range sp["attributes"].([]any) {
		m := a.(map[string]any)
		if m["key"] == key {
			return m["value"].(map[string]any)
		}
	}
	return nil
}

func strOf(sp map[string]any, key string) string {
	if v := attrVal(sp, key); v != nil {
		s, _ := v["stringValue"].(string)
		return s
	}
	return ""
}

func intOf(sp map[string]any, key string) string {
	if v := attrVal(sp, key); v != nil {
		s, _ := v["intValue"].(string)
		return s
	}
	return ""
}

func traceEv(action, outcome string, data map[string]any) types.AuditEvent {
	ev := goldenEvent()
	ev.ID = uuid.New()
	ev.Action, ev.Outcome = action, outcome
	raw, _ := json.Marshal(data)
	ev.Data = raw
	return ev
}

func spanIDOfEvent(ev types.AuditEvent) string {
	sum := sha256.Sum256(ev.ID[:])
	return hex.EncodeToString(sum[:8])
}

// baseCall is a complete 200 call with no usage and no tool.
func baseCall() *egress.CallEnd {
	answered := callStart.Add(300 * time.Millisecond)
	return &egress.CallEnd{
		SpanID: callSpanID, Context: egress.CallContextRun,
		StartedAt: callStart, SentAt: callStart.Add(100 * time.Millisecond), AnsweredAt: &answered,
		EndedAt: callStart.Add(900 * time.Millisecond), Status: 200, Ending: egress.CallEndingComplete,
	}
}

// callEv is the call-end row of c as wardynd writes it: the record's fields plus the request's host, port,
// method and rule source, with the run's evidence source.
func callEv(c *egress.CallEnd, extra map[string]any) types.AuditEvent {
	data := map[string]any{"host": "api.example.com", "port": 443, "method": "POST", "rule_source": "policy:allow", "evidence_source": "wardyn"}
	c.AuditFields(data, c.EndedAt)
	for k, v := range extra {
		if v == nil {
			delete(data, k)
		} else {
			data[k] = v
		}
	}
	return traceEv(egress.CallEndAction, c.AuditOutcome(c.EndedAt), data)
}

func usageRecord(vendor string, u modelusage.Usage) *egress.ModelUsage {
	return &egress.ModelUsage{
		CallID: uuid.New(), Vendor: vendor, Host: "api.example.com", Model: u.Model,
		Input: u.Input, Output: u.Output, CacheRead: u.CacheRead, CacheWrite: u.CacheWrite, Reasoning: u.Reasoning,
		State: string(u.State), Reason: string(u.Reason),
	}
}

func parseFixture(t *testing.T, shape modelusage.Shape, o modelusage.Options, file string) modelusage.Usage {
	t.Helper()
	b, err := os.ReadFile("../../modelusage/testdata/" + file)
	if err != nil {
		t.Fatal(err)
	}
	p := modelusage.NewParser(shape, o)
	_, _ = p.Write(b)
	return p.Result()
}

func meteredSpan(t *testing.T, vendor string, u modelusage.Usage, requestModel, ruleSource string) map[string]any {
	t.Helper()
	c := baseCall()
	c.Usage, c.RequestModel = usageRecord(vendor, u), requestModel
	extra := map[string]any{}
	if ruleSource != "" {
		extra["rule_source"] = ruleSource
	}
	x := exportRows(t, traced, callEv(c, extra))
	if len(x.spans) != 1 {
		t.Fatalf("%d spans", len(x.spans))
	}
	return x.spans[0]
}

const (
	goldenAllowSpans  = `{"resourceSpans":[{"resource":{"attributes":[{"key":"service.name","value":{"stringValue":"wardynd"}}]},"scopeSpans":[{"scope":{"name":"wardynd"},"spans":[{"traceId":"0af7651916cd43dd8448eb211c80319c","spanId":"eac5c8a9e606a4b6","parentSpanId":"b7ad6b7169203331","flags":1,"name":"egress.allow","kind":1,"startTimeUnixNano":"1793707200123456789","endTimeUnixNano":"1793707200123456789","attributes":[{"key":"wardyn.run_id","value":{"stringValue":"11111111-2222-3333-4444-555555555555"}},{"key":"wardyn.outcome","value":{"stringValue":"allowed"}},{"key":"wardyn.correlation_id","value":{"stringValue":"00-0af7651916cd43dd8448eb211c80319c-b7ad6b7169203331-01"}}]}]}]}]}`
	goldenCreateSpans = `{"resourceSpans":[{"resource":{"attributes":[{"key":"service.name","value":{"stringValue":"wardynd"}}]},"scopeSpans":[{"scope":{"name":"wardynd"},"spans":[{"traceId":"9bf1b5433aade46f7da23e241669eca2","spanId":"eac5c8a9e606a4b6","flags":1,"name":"run.create","kind":1,"startTimeUnixNano":"1793707200123456789","endTimeUnixNano":"1793707200123456789","attributes":[{"key":"wardyn.run_id","value":{"stringValue":"11111111-2222-3333-4444-555555555555"}},{"key":"wardyn.outcome","value":{"stringValue":"success"}},{"key":"wardyn.correlation_id","value":{"stringValue":"build-42"}}]}]}]}]}`
)

// TestOTLPTraces_UntracedRowsUnchanged: the span bytes of rows with no trace id are the ones the sink wrote before
// traced runs existed, plus the sampled flag every span carries, whatever else their
// data holds (a span_id and a run_owner are ignored).
func TestOTLPTraces_UntracedRowsUnchanged(t *testing.T) {
	allow := goldenEvent()
	allow.Action, allow.Outcome = "egress.allow", "allowed"
	allow.Data = json.RawMessage(`{"correlation_id":"` + validTP + `","host":"example.com","path":"/x","span_id":"b7ad6b7169203331"}`)
	create := goldenEvent()
	create.Action, create.Outcome = "run.create", "success"
	create.Data = json.RawMessage(`{"correlation_id":"build-42","run_owner":"alice"}`)
	for name, tc := range map[string]struct {
		ev   types.AuditEvent
		want string
	}{"egress.allow": {allow, goldenAllowSpans}, "run.create": {create, goldenCreateSpans}} {
		x := exportRows(t, nil, tc.ev)
		if x.rawSpans != tc.want {
			t.Errorf("%s span bytes changed:\n got %s\nwant %s", name, x.rawSpans, tc.want)
		}
	}
}

func TestOTLPTraces_RunSpanIsRootWithLink(t *testing.T) {
	pre := func(f *sinks.Fanout) {
		f.EnrichRuns(lookupCorr(validTP), nil, nil)
		traced(f)
	}
	x := exportRows(t, pre, traceEv("run.trace.start", "success", map[string]any{}))
	sp := x.spans[0]
	if sp["name"] != "wardyn.run" || sp["traceId"] != minted || sp["spanId"] != tracectx.RunSpanID(minted, traceRun) {
		t.Errorf("run span = %v", sp)
	}
	if _, ok := sp["parentSpanId"]; ok {
		t.Errorf("the run span has a parent: %v", sp["parentSpanId"])
	}
	if sp["startTimeUnixNano"] != sp["endTimeUnixNano"] || sp["kind"] != float64(1) {
		t.Errorf("run span is not a zero-length INTERNAL span: %v", sp)
	}
	links, _ := sp["links"].([]any)
	if len(links) != 1 {
		t.Fatalf("links = %v", sp["links"])
	}
	l := links[0].(map[string]any)
	if l["traceId"] != tpTraceID || l["spanId"] != tpParent {
		t.Errorf("link = %v, want the caller's %s/%s", l, tpTraceID, tpParent)
	}
	if got := l["attributes"].([]any)[0].(map[string]any); got["key"] != "wardyn.link.source" || got["value"].(map[string]any)["stringValue"] != "correlation_id" {
		t.Errorf("link attribute = %v", got)
	}
	if strOf(sp, "wardyn.evidence_source") != "wardyn" || strOf(sp, "wardyn.correlation_id") != validTP {
		t.Errorf("run span attributes = %v", sp["attributes"])
	}

	// A correlation id that is not a traceparent gives no link.
	for _, corr := range []string{"build-42", strings.ToUpper(validTP), "01" + validTP[2:]} {
		pre := func(f *sinks.Fanout) { f.EnrichRuns(lookupCorr(corr), nil, nil); traced(f) }
		sp := exportRows(t, pre, traceEv("run.trace.start", "success", map[string]any{})).spans[0]
		if _, ok := sp["links"]; ok {
			t.Errorf("correlation id %q gave a link: %v", corr, sp["links"])
		}
	}
}

func TestOTLPTraces_TwoRunsOneCallerTrace(t *testing.T) {
	runB := uuid.MustParse("aaaaaaaa-2222-3333-4444-555555555555")
	const mintedB = "5bf92f3577b34da6a3ce929d0e0e4737"
	pre := func(f *sinks.Fanout) {
		f.EnrichRuns(lookupCorr(validTP), nil, nil)
		f.EnrichTraces(func(_ context.Context, id uuid.UUID) (string, bool, error) {
			if id == runB {
				return mintedB, true, nil
			}
			return minted, true, nil
		})
	}
	evB := traceEv("run.trace.start", "success", map[string]any{})
	evB.RunID = &runB
	x := exportRows(t, pre, traceEv("run.trace.start", "success", map[string]any{}), evB)
	if len(x.spans) != 2 || x.spans[0]["traceId"] == x.spans[1]["traceId"] {
		t.Fatalf("spans = %v; want two traces", x.spans)
	}
	for _, sp := range x.spans {
		l := sp["links"].([]any)[0].(map[string]any)
		if l["traceId"] != tpTraceID || l["spanId"] != tpParent || sp["traceId"] == tpTraceID {
			t.Errorf("span %v does not link the caller's span from its own trace", sp)
		}
	}
}

func TestOTLPTraces_HexShapedSecretNeverAnID(t *testing.T) {
	const registered = "0123456789abcdef0123456789abcdef"
	corr := "00-" + registered + "-" + tpParent + "-01"
	run := traceRun
	reg := secretmask.NewRegistry()
	if err := reg.Add(run, []byte(registered)); err != nil {
		t.Fatal(err)
	}
	notWhole := func(_ uuid.UUID, b []byte) ([]byte, bool) { return b, false }
	for name, mask := range map[string]sinks.RunValueMasker{"whole": registryMasker(reg), "not whole": notWhole} {
		pre := func(f *sinks.Fanout) { f.EnrichRuns(lookupCorr(corr), mask, nil); traced(f) }
		x := exportRows(t, pre,
			traceEv("run.trace.start", "success", map[string]any{}),
			traceEv("egress.allow", "allowed", map[string]any{"host": "a.test"}),
			callEv(baseCall(), nil))
		if len(x.spans) != 3 {
			t.Fatalf("%s: %d spans", name, len(x.spans))
		}
		if strings.Contains(x.rawSpans, registered) || strings.Contains(x.rawLogs, registered) {
			t.Errorf("%s: the registered value reached the collector", name)
		}
		for _, sp := range x.spans {
			if _, ok := sp["links"]; ok {
				t.Errorf("%s: a link was built from a correlation id the masker changed: %v", name, sp["links"])
			}
			if sp["traceId"] != minted {
				t.Errorf("%s: trace id %v is not the minted one", name, sp["traceId"])
			}
		}
	}
}

func TestOTLPTraces_CallSpanTimesAndParent(t *testing.T) {
	x := exportRows(t, traced, callEv(baseCall(), nil))
	sp := x.spans[0]
	if sp["name"] != "POST" || sp["kind"] != float64(3) || sp["traceId"] != minted || sp["spanId"] != callSpanID {
		t.Errorf("call span = %v", sp)
	}
	if sp["parentSpanId"] != tracectx.RunSpanID(minted, traceRun) {
		t.Errorf("parent = %v, want the run span", sp["parentSpanId"])
	}
	if sp["startTimeUnixNano"] != "1796126400000000000" || sp["endTimeUnixNano"] != "1796126400900000000" {
		t.Errorf("times = %v..%v", sp["startTimeUnixNano"], sp["endTimeUnixNano"])
	}
	events := sp["events"].([]any)
	if len(events) != 2 || events[0].(map[string]any)["name"] != "wardyn.sent" || events[1].(map[string]any)["name"] != "wardyn.answered" ||
		events[0].(map[string]any)["timeUnixNano"] != "1796126400100000000" || events[1].(map[string]any)["timeUnixNano"] != "1796126400300000000" {
		t.Errorf("events = %v", events)
	}
	if _, ok := sp["status"]; ok {
		t.Errorf("a 200 complete call has a status: %v", sp["status"])
	}
	if strOf(sp, "http.request.method") != "POST" || strOf(sp, "server.address") != "api.example.com" ||
		intOf(sp, "server.port") != "443" || intOf(sp, "http.response.status_code") != "200" ||
		strOf(sp, "wardyn.rule_source") != "policy:allow" || strOf(sp, "wardyn.call.ending") != "complete" ||
		strOf(sp, "wardyn.trace.context") != "run" || strOf(sp, "wardyn.outcome") != "success" {
		t.Errorf("attributes = %v", sp["attributes"])
	}
	var rec map[string]any
	for _, l := range x.logs {
		rec = l
	}
	if rec["spanId"] != callSpanID || rec["traceId"] != minted {
		t.Errorf("log record ids = %v/%v, want the span's %s/%s", rec["traceId"], rec["spanId"], minted, callSpanID)
	}
}

func TestOTLPTraces_SpanIDHonouredOnlyOnDecisions(t *testing.T) {
	run := tracectx.RunSpanID(minted, traceRun)
	allow := traceEv("egress.allow", "allowed", map[string]any{"host": "a.test", "span_id": callSpanID})
	deny := traceEv("egress.deny", "denied", map[string]any{"host": "a.test", "span_id": callSpanID})
	hold := traceEv("egress.hold", "success", map[string]any{"host": "a.test", "span_id": callSpanID})
	exec := traceEv("run.exec", "success", map[string]any{"span_id": callSpanID})
	plain := traceEv("egress.allow", "allowed", map[string]any{"host": "a.test"})
	x := exportRows(t, traced, allow, deny, hold, exec, plain)
	want := map[string]string{allow.ID.String(): callSpanID, deny.ID.String(): callSpanID, hold.ID.String(): run, exec.ID.String(): run, plain.ID.String(): run}
	for i, ev := range []types.AuditEvent{allow, deny, hold, exec, plain} {
		sp := x.spans[i]
		if sp["spanId"] != spanIDOfEvent(ev) || sp["parentSpanId"] != want[ev.ID.String()] {
			t.Errorf("%s: span %v parent %v, want its own id %s under %s", ev.Action, sp["spanId"], sp["parentSpanId"], spanIDOfEvent(ev), want[ev.ID.String()])
		}
	}
}

func TestOTLPTraces_GenAIAnthropic(t *testing.T) {
	u := parseFixture(t, modelusage.ShapeAnthropicMessages, modelusage.Options{Stream: true}, "anthropic_stream_cache.sse")
	if u.Input == 0 || u.Output == 0 {
		t.Fatalf("fixture gave %+v", u)
	}
	sp := meteredSpan(t, "anthropic", u, u.Model, "")
	if sp["name"] != "chat "+u.Model || strOf(sp, "gen_ai.operation.name") != "chat" || strOf(sp, "gen_ai.provider.name") != "anthropic" ||
		strOf(sp, "gen_ai.request.model") != u.Model {
		t.Errorf("span = %v", sp)
	}
	if attrVal(sp, "gen_ai.response.model") != nil {
		t.Error("gen_ai.response.model is set although it equals the request model")
	}
	if attrVal(sp, "gen_ai.usage.input_tokens")["intValue"] == nil {
		t.Errorf("input_tokens is not an intValue: %v", attrVal(sp, "gen_ai.usage.input_tokens"))
	}

	// Cache is reported apart from input: the span's input is the sum.
	b := `data: {"type":"message_start","message":{"model":"m","usage":{"input_tokens":5,"cache_creation_input_tokens":100,"cache_read_input_tokens":200,"output_tokens":1}}}` + "\n" +
		`data: {"type":"message_delta","delta":{},"usage":{"output_tokens":9}}` + "\n"
	p := modelusage.NewParser(modelusage.ShapeAnthropicMessages, modelusage.Options{Stream: true})
	_, _ = p.Write([]byte(b))
	cu := p.Result()
	sp = meteredSpan(t, "anthropic", cu, "m-requested", "")
	if intOf(sp, "gen_ai.usage.input_tokens") != "305" || intOf(sp, "gen_ai.usage.output_tokens") != "9" ||
		intOf(sp, "gen_ai.usage.cache_read.input_tokens") != "200" || intOf(sp, "gen_ai.usage.cache_write.input_tokens") != "100" {
		t.Errorf("tokens = %v (parsed %+v)", sp["attributes"], cu)
	}
	if strOf(sp, "gen_ai.response.model") != "m" || attrVal(sp, "gen_ai.usage.reasoning.output_tokens") != nil {
		t.Errorf("response model or reasoning wrong: %v", sp["attributes"])
	}
}

func TestOTLPTraces_GenAIOpenAIAndOllama(t *testing.T) {
	chat := parseFixture(t, modelusage.ShapeOpenAIChat, modelusage.Options{Stream: true, IncludeUsage: true}, "openai_chat_stream_usage.sse")
	sp := meteredSpan(t, "openai", chat, chat.Model, "")
	if strOf(sp, "gen_ai.provider.name") != "openai" || intOf(sp, "gen_ai.usage.input_tokens") != "120" || intOf(sp, "gen_ai.usage.output_tokens") != "40" ||
		intOf(sp, "gen_ai.usage.cache_read.input_tokens") != "64" || intOf(sp, "gen_ai.usage.reasoning.output_tokens") != "12" {
		t.Errorf("openai chat = %v", sp["attributes"])
	}
	resp := parseFixture(t, modelusage.ShapeOpenAIResponses, modelusage.Options{Stream: true}, "openai_responses_stream.sse")
	sp = meteredSpan(t, "openai", resp, resp.Model, "")
	if intOf(sp, "gen_ai.usage.input_tokens") != "37" || intOf(sp, "gen_ai.usage.output_tokens") != "11" {
		t.Errorf("openai responses = %v", sp["attributes"])
	}
	oll := parseFixture(t, modelusage.ShapeOllama, modelusage.Options{}, "ollama_chat_stream.ndjson")
	sp = meteredSpan(t, "ollama", oll, oll.Model, "")
	if strOf(sp, "gen_ai.provider.name") != "ollama" || intOf(sp, "gen_ai.usage.input_tokens") != "26" || intOf(sp, "gen_ai.usage.output_tokens") != "282" {
		t.Errorf("ollama = %v", sp["attributes"])
	}
}

func TestOTLPTraces_GenAIAzureAndBedrock(t *testing.T) {
	u := modelusage.Usage{Model: "gpt-5", Input: 7, Output: 3, State: modelusage.StateCounted}
	if got := strOf(meteredSpan(t, "openai", u, "gpt-5", "brokered:azure"), "gen_ai.provider.name"); got != "azure.ai.openai" {
		t.Errorf("azure openai provider = %q", got)
	}
	if got := strOf(meteredSpan(t, "anthropic", u, "m", "brokered:azure"), "gen_ai.provider.name"); got != "azure.ai.inference" {
		t.Errorf("azure other provider = %q", got)
	}
	bu := modelusage.Usage{Model: "anthropic.claude", Input: 100, Output: 5, CacheRead: 40, CacheWrite: 10, State: modelusage.StateCounted}
	sp := meteredSpan(t, "bedrock", bu, "anthropic.claude", "")
	if strOf(sp, "gen_ai.provider.name") != "aws.bedrock" || intOf(sp, "gen_ai.usage.input_tokens") != "150" {
		t.Errorf("bedrock = %v", sp["attributes"])
	}
}

func TestOTLPTraces_GenAIPartialAndUncounted(t *testing.T) {
	sp := meteredSpan(t, "openai", modelusage.Usage{Model: "m", Output: 7, State: modelusage.StatePartial, Reason: modelusage.ReasonStreamCut}, "m", "")
	if intOf(sp, "gen_ai.usage.output_tokens") != "7" || attrVal(sp, "gen_ai.usage.input_tokens") != nil || strOf(sp, "wardyn.usage.state") != "partial" ||
		strOf(sp, "wardyn.usage.reason") != "stream_cut" {
		t.Errorf("partial = %v", sp["attributes"])
	}
	u := parseFixture(t, modelusage.ShapeOpenAIChat, modelusage.Options{Stream: true}, "openai_chat_stream_nousage.sse")
	sp = meteredSpan(t, "openai", u, u.Model, "")
	for _, k := range []string{"gen_ai.usage.input_tokens", "gen_ai.usage.output_tokens", "gen_ai.usage.cache_read.input_tokens", "gen_ai.usage.reasoning.output_tokens"} {
		if attrVal(sp, k) != nil {
			t.Errorf("an uncounted call has %s", k)
		}
	}
	if strOf(sp, "wardyn.usage.state") != "uncounted" || strOf(sp, "wardyn.usage.reason") != "stream_without_usage" {
		t.Errorf("uncounted = %v", sp["attributes"])
	}
}

func TestOTLPTraces_GenAIPartialCacheOnlyInput(t *testing.T) {
	cases := []struct {
		vendor string
		u      modelusage.Usage
		want   string
	}{
		{"anthropic", modelusage.Usage{CacheRead: 500, Output: 3, State: modelusage.StatePartial}, "500"},
		{"bedrock", modelusage.Usage{CacheWrite: 40, Output: 3, State: modelusage.StatePartial}, "40"},
		{"openai", modelusage.Usage{CacheRead: 500, Output: 3, State: modelusage.StatePartial}, ""},
	}
	for _, tc := range cases {
		sp := meteredSpan(t, tc.vendor, tc.u, "m", "")
		if got := intOf(sp, "gen_ai.usage.input_tokens"); got != tc.want {
			t.Errorf("%s: input_tokens = %q, want %q (%v)", tc.vendor, got, tc.want, sp["attributes"])
		}
	}
}

func TestOTLPTraces_EvidenceSourceNeverDefaultsForRunnerInput(t *testing.T) {
	rows := func(evidence any) []types.AuditEvent {
		c := callEv(baseCall(), map[string]any{"evidence_source": evidence})
		allow := traceEv("egress.allow", "allowed", map[string]any{"host": "a.test", "span_id": callSpanID, "evidence_source": evidence})
		exec := traceEv("run.exec", "success", map[string]any{"relay": map[string]any{"runner": "r1"}, "evidence_source": evidence})
		return []types.AuditEvent{c, allow, exec}
	}
	for _, tc := range []struct {
		name     string
		evidence any
		want     string
	}{{"missing", nil, "runner_asserted"}, {"wardyn", "wardyn", "wardyn"}, {"forged", "forged", "runner_asserted"}, {"sandbox", "sandbox", "sandbox"}} {
		x := exportRows(t, traced, rows(tc.evidence)...)
		if len(x.spans) != 3 {
			t.Fatalf("%d spans", len(x.spans))
		}
		for i, sp := range x.spans {
			if got := strOf(sp, "wardyn.evidence_source"); got != tc.want {
				t.Errorf("%s: span %d (%v) exports %q, want %q", tc.name, i, sp["name"], got, tc.want)
			}
		}
	}
	create := exportRows(t, traced, traceEv("run.create", "success", map[string]any{})).spans[0]
	if got := strOf(create, "wardyn.evidence_source"); got != "wardyn" {
		t.Errorf("a run.create row without the field exports %q, want wardyn", got)
	}
}

func TestOTLPTraces_MCPToolSpan(t *testing.T) {
	c := baseCall()
	c.Tool = "search"
	sp := exportRows(t, traced, callEv(c, nil)).spans[0]
	if sp["name"] != "tools/call search" || strOf(sp, "mcp.method.name") != "tools/call" || strOf(sp, "gen_ai.operation.name") != "execute_tool" ||
		strOf(sp, "gen_ai.tool.name") != "search" || sp["kind"] != float64(3) {
		t.Errorf("tool span = %v", sp)
	}
	if attrVal(sp, "gen_ai.provider.name") != nil || attrVal(sp, "gen_ai.request.model") != nil {
		t.Errorf("a tool span has model attributes: %v", sp["attributes"])
	}
}

func TestOTLPTraces_HTTPCallSpan(t *testing.T) {
	bad := baseCall()
	bad.Status = 502
	sp := exportRows(t, traced, callEv(bad, map[string]any{"path": "/secret/path", "cause": "c", "matched_rule": "r", "approval_id": "a", "decision": "allow"})).spans[0]
	if sp["name"] != "POST" || sp["status"].(map[string]any)["code"] != float64(2) || strOf(sp, "error.type") != "502" || intOf(sp, "http.response.status_code") != "502" {
		t.Errorf("502 span = %v", sp)
	}
	for _, k := range []string{"url.path", "wardyn.decision", "wardyn.cause", "wardyn.matched_rule", "wardyn.approval_id"} {
		if attrVal(sp, k) != nil {
			t.Errorf("a call span has %s", k)
		}
	}
	if strings.Contains(exportRows(t, traced, callEv(bad, map[string]any{"path": "/secret/path"})).rawSpans, "/secret/path") {
		t.Error("the call row's path reached a span")
	}

	noMethod := exportRows(t, traced, callEv(baseCall(), map[string]any{"method": nil})).spans[0]
	if noMethod["name"] != "HTTP" || attrVal(noMethod, "http.request.method") != nil {
		t.Errorf("no-method span = %v", noMethod)
	}

	cut := baseCall()
	cut.Ending = egress.CallEndingCut
	sp = exportRows(t, traced, callEv(cut, nil)).spans[0]
	if sp["status"].(map[string]any)["code"] != float64(2) || strOf(sp, "error.type") != "cut" || strOf(sp, "wardyn.call.ending") != "cut" {
		t.Errorf("cut span = %v", sp)
	}
	failed := baseCall()
	failed.AnsweredAt, failed.Status, failed.Ending = nil, 0, egress.CallEndingError
	sp = exportRows(t, traced, callEv(failed, nil)).spans[0]
	if strOf(sp, "error.type") != "transport_error" || attrVal(sp, "http.response.status_code") != nil || len(sp["events"].([]any)) != 1 {
		t.Errorf("failed span = %v", sp)
	}
	refused := baseCall()
	refused.Ending = egress.CallEndingRefused
	if got := strOf(exportRows(t, traced, callEv(refused, nil)).spans[0], "error.type"); got != "refused" {
		t.Errorf("refused error.type = %q", got)
	}
}

func TestOTLPTraces_NoMarkerInAnyShape(t *testing.T) {
	marks := map[string]any{"path": "/PATHMARKER", "unknown_key": "CREDMARKER", "CREDMARKER": "CREDMARKER"}
	merge := func(d map[string]any) map[string]any {
		for k, v := range marks {
			d[k] = v
		}
		return d
	}
	decision := traceEv("egress.allow", "allowed", merge(map[string]any{"host": "a.test"}))
	call := callEv(baseCall(), marks)
	runStart := traceEv("run.trace.start", "success", merge(map[string]any{}))
	other := traceEv("run.exec", "success", merge(map[string]any{}))
	x := exportRows(t, traced, decision, call, runStart, other)
	if strings.Contains(x.rawSpans+x.rawLogs, "CREDMARKER") {
		t.Error("an unknown data key's value reached the collector")
	}
	for _, sp := range x.spans {
		raw, _ := json.Marshal(sp)
		has := strings.Contains(string(raw), "PATHMARKER")
		if sp["name"] == "egress.allow" {
			if strOf(sp, "url.path") != "/PATHMARKER" {
				t.Errorf("the decision span lost its url.path: %v", sp["attributes"])
			}
		} else if has {
			t.Errorf("span %v holds the path marker: %s", sp["name"], raw)
		}
	}
	if strings.Contains(x.rawLogs, "PATHMARKER") {
		t.Error("a log record holds the path marker")
	}
}

func TestOTLPTraces_NeverSensitiveKeys(t *testing.T) {
	never := []string{"gen_ai.input.messages", "gen_ai.output.messages", "gen_ai.system_instructions", "gen_ai.tool.call.arguments",
		"gen_ai.tool.call.result", "url.full", "url.query"}
	plant := map[string]any{"gen_ai.input.messages": "M", "url.full": "U", "url.query": "Q", "http.request.header.authorization": "H", "headers": map[string]any{"a": "b"}}
	metered := baseCall()
	metered.Usage = usageRecord("anthropic", modelusage.Usage{Model: "m", Input: 1, Output: 2, State: modelusage.StateCounted})
	tool := baseCall()
	tool.Tool = "search"
	x := exportRows(t, traced,
		callEv(metered, plant), callEv(tool, plant), callEv(baseCall(), plant),
		traceEv("egress.allow", "allowed", plant), traceEv("egress.deny", "denied", plant),
		traceEv("run.trace.start", "success", plant), traceEv("run.exec", "success", plant))
	if len(x.spans) != 7 {
		t.Fatalf("%d spans", len(x.spans))
	}
	for _, sp := range x.spans {
		for _, a := range sp["attributes"].([]any) {
			key := a.(map[string]any)["key"].(string)
			for _, n := range never {
				if key == n {
					t.Errorf("span %v carries %s", sp["name"], key)
				}
			}
			if strings.HasPrefix(key, "http.request.header") || strings.HasPrefix(key, "http.response.header") {
				t.Errorf("span %v carries the header key %s", sp["name"], key)
			}
		}
	}
	if strings.Contains(x.rawSpans, `"M"`) || strings.Contains(x.rawSpans, `"U"`) || strings.Contains(x.rawSpans, `"Q"`) || strings.Contains(x.rawSpans, `"H"`) {
		t.Error("a planted value reached a span")
	}
}

func TestOTLPTraces_RedactedIDsFallBack(t *testing.T) {
	hmac := strings.Repeat("ab", 32)
	run := traceRun
	ev := traceEv("egress.allow", "allowed", map[string]any{"host": "a.test", "trace_id": hmac, "span_id": callSpanID})
	x := exportRows(t, nil, ev)
	sp := x.spans[0]
	if sp["traceId"] != strings.ReplaceAll(run.String(), "-", "") || sp["spanId"] != spanIDOfEvent(ev) {
		t.Errorf("a hashed trace id gave %v/%v, want the untraced ids", sp["traceId"], sp["spanId"])
	}
	if _, ok := sp["parentSpanId"]; ok {
		t.Errorf("an untraced row got the parent %v", sp["parentSpanId"])
	}
	if attrVal(sp, "wardyn.evidence_source") != nil || strings.Contains(x.rawSpans, hmac) {
		t.Errorf("the untraced span changed: %v", sp)
	}
	// A hashed span id on a row of a valid trace is not a parent.
	ev = traceEv("egress.allow", "allowed", map[string]any{"host": "a.test", "trace_id": minted, "span_id": hmac[:16] + "XY"})
	sp = exportRows(t, nil, ev).spans[0]
	if sp["traceId"] != minted || sp["parentSpanId"] != tracectx.RunSpanID(minted, run) {
		t.Errorf("an invalid span id was honoured: %v", sp)
	}
}
