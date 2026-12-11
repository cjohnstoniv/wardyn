// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package sinks

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"strconv"
	"strings"
	"time"

	"github.com/cjohnstoniv/wardyn/internal/egress"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// The span builders of a traced run's rows. Every attribute value comes from the row's data, which the
// recorder masked before it stored the row; nothing here reads a header, a URL or a message body. The
// OpenTelemetry GenAI and MCP attribute keys sit in this file and nowhere else in the package.

const (
	spanKindClient = 3 // OTLP's SPAN_KIND_CLIENT
	statusError    = 2 // OTLP's STATUS_CODE_ERROR

	attrOperationName  = "gen_ai.operation.name"
	attrProviderName   = "gen_ai.provider.name"
	attrRequestModel   = "gen_ai.request.model"
	attrResponseModel  = "gen_ai.response.model"
	attrRequestStream  = "gen_ai.request.stream"
	attrInputTokens    = "gen_ai.usage.input_tokens"
	attrOutputTokens   = "gen_ai.usage.output_tokens"
	attrCacheReadToks  = "gen_ai.usage.cache_read.input_tokens"
	attrCacheWriteToks = "gen_ai.usage.cache_write.input_tokens"
	attrReasoningToks  = "gen_ai.usage.reasoning.output_tokens"
	attrToolName       = "gen_ai.tool.name"
	attrMCPMethod      = "mcp.method.name"

	opChat        = "chat"
	opExecuteTool = "execute_tool"
	mcpToolsCall  = "tools/call"

	evidenceWardyn         = "wardyn"
	evidenceRunnerAsserted = string(types.RunEvidenceRunnerAsserted)
	evidenceSandbox        = "sandbox"
)

// spanRow is a traced row's data, read with exact key names: a key spelled in another case is an unknown key.
type spanRow map[string]any

// readSpanRow reads data as a JSON object, numbers exact; nil when it is not one.
func readSpanRow(data json.RawMessage) spanRow {
	var m map[string]any
	if decodeOneObject(data, &m, (*json.Decoder).UseNumber) != nil || m == nil {
		return nil
	}
	return m
}

// errNotOneObject is a payload that is not exactly one JSON value.
var errNotOneObject = errors.New("sinks: not exactly one JSON value")

// decodeOneObject decodes data into v and requires nothing but white space after the value, as json.Unmarshal
// does: the scrub and the encoder both read a row through it, so neither accepts what the other refuses.
func decodeOneObject(data []byte, v any, opts ...func(*json.Decoder)) error {
	dec := json.NewDecoder(bytes.NewReader(data))
	for _, o := range opts {
		o(dec)
	}
	if err := dec.Decode(v); err != nil {
		return err
	}
	if _, err := dec.Token(); err != io.EOF {
		return errNotOneObject
	}
	return nil
}

func (r spanRow) str(key string) string {
	s, _ := r[key].(string)
	return s
}

func (r spanRow) has(key string) bool {
	v, ok := r[key]
	return ok && v != nil
}

func (r spanRow) num(key string) (int64, bool) {
	n, ok := r[key].(json.Number)
	if !ok {
		return 0, false
	}
	v, err := n.Int64()
	return v, err == nil
}

func (r spanRow) obj(key string) spanRow {
	m, _ := r[key].(map[string]any)
	return m
}

// nanos is the Unix time of a recorded RFC 3339 time, as a decimal string for OTLP.
func (r spanRow) nanos(key string) (string, int64, bool) {
	t, err := time.Parse(time.RFC3339Nano, r.str(key))
	if err != nil || t.IsZero() || !egress.NanosRepresentable(t) {
		return "", 0, false
	}
	n := t.UnixNano()
	return strconv.FormatInt(n, 10), n, true
}

// evidenceSource is the span's wardyn.evidence_source. A row wardynd built about a relayed or runner-made
// record never reads as Wardyn's own witness when its field is missing or not one of the three values.
func evidenceSource(ev types.AuditEvent, row spanRow) string {
	switch s := row.str("evidence_source"); s {
	case evidenceWardyn, evidenceRunnerAsserted, evidenceSandbox:
		return s
	}
	if ev.Action == egress.CallEndAction || row.has("span_id") || row.has("relay") {
		return evidenceRunnerAsserted
	}
	return evidenceWardyn
}

// baseAttrs are the three attributes every span has, from the row.
func baseAttrs(ev types.AuditEvent) []otlpSpanAttr {
	attrs := []otlpSpanAttr{
		strAttr("wardyn.run_id", ev.RunID.String()),
		strAttr("wardyn.outcome", ev.Outcome),
	}
	if id := correlationID(ev.Data); id != "" {
		attrs = append(attrs, strAttr("wardyn.correlation_id", id))
	}
	if cl, env := runContext(ev.Data); cl != "" || env != "" {
		if cl != "" {
			attrs = append(attrs, strAttr("wardyn.client", cl))
		}
		if env != "" {
			attrs = append(attrs, strAttr("wardyn.environment", env))
		}
	}
	return attrs
}

// strFrom adds key as a string attribute named name when the row has a non-empty string under key.
func strFrom(attrs []otlpSpanAttr, row spanRow, key, name string) []otlpSpanAttr {
	if s := row.str(key); s != "" {
		attrs = append(attrs, strAttr(name, s))
	}
	return attrs
}

// identityAttrs are the run's owner, workload and sponsor, and its policy, as the row records them.
func identityAttrs(attrs []otlpSpanAttr, row spanRow) []otlpSpanAttr {
	for _, k := range []string{"run_owner", "run_workload", "sponsor", "policy_digest"} {
		attrs = strFrom(attrs, row, k, "wardyn."+k)
	}
	switch g := row["policy_generation"].(type) {
	case string:
		if g != "" {
			attrs = append(attrs, strAttr("wardyn.policy_generation", g))
		}
	case json.Number:
		attrs = append(attrs, strAttr("wardyn.policy_generation", g.String()))
	}
	return attrs
}

// httpAttrs are the request's method and address from the row; status adds the answer's code when it is above 0.
func httpAttrs(attrs []otlpSpanAttr, row spanRow, status int64) []otlpSpanAttr {
	attrs = strFrom(attrs, row, "method", "http.request.method")
	attrs = strFrom(attrs, row, "host", "server.address")
	if p, ok := row.num("port"); ok && p > 0 {
		attrs = append(attrs, intAttr("server.port", p))
	}
	if status > 0 {
		attrs = append(attrs, intAttr("http.response.status_code", status))
	}
	return attrs
}

// tracedSpan is the span of a traced row that has no span of its own kind: today's, with the ids of the trace and
// the evidence source.
func tracedSpan(ev types.AuditEvent, ids traceIDs, row spanRow) otlpSpan {
	s := plainSpan(ev, ids)
	s.Attributes = append(s.Attributes, strAttr("wardyn.evidence_source", evidenceSource(ev, row)))
	return s
}

// runSpan is the root span of a traced run.
func runSpan(ev types.AuditEvent, ids traceIDs, row spanRow) otlpSpan {
	s := tracedSpan(ev, ids, row)
	s.Name = "wardyn.run"
	if ids.linkTrace != "" {
		s.Links = []otlpSpanLink{{
			TraceID:    ids.linkTrace,
			SpanID:     ids.linkSpan,
			Attributes: []otlpSpanAttr{strAttr("wardyn.link.source", "correlation_id")},
		}}
	}
	return s
}

// decisionSpan is the zero-length span of an egress decision of a traced run.
func decisionSpan(ev types.AuditEvent, ids traceIDs, row spanRow) otlpSpan {
	s := plainSpan(ev, ids)
	attrs := append(s.Attributes, strAttr("wardyn.decision", strings.TrimPrefix(ev.Action, "egress.")))
	attrs = strFrom(attrs, row, "rule_source", "wardyn.rule_source")
	attrs = httpAttrs(attrs, row, 0)
	attrs = strFrom(attrs, row, "path", "url.path")
	for _, k := range []string{"approval_id", "cause", "matched_rule", "gateway_call_id"} {
		attrs = strFrom(attrs, row, k, "wardyn."+k)
	}
	attrs = identityAttrs(attrs, row)
	s.Attributes = append(attrs, strAttr("wardyn.evidence_source", evidenceSource(ev, row)))
	return s
}

// callSpan is the span of one call the run's proxy sent, from its call-end row. ok is false when the row's times
// cannot be read, and the caller builds the row's plain span instead.
func callSpan(ev types.AuditEvent, ids traceIDs, row spanRow) (otlpSpan, bool) {
	startS, start, ok1 := row.nanos("started_at")
	endS, end, ok2 := row.nanos("ended_at")
	if !ok1 || !ok2 || end < start {
		return otlpSpan{}, false
	}
	status, _ := row.num("status")
	ending := row.str("ending")
	usage := row.obj("usage")
	tool := row.str("tool")
	model := row.str("request_model")

	s := otlpSpan{
		TraceID: ids.trace, SpanID: ids.span, ParentSpanID: ids.parent,
		Kind: spanKindClient, StartTimeUnixNano: startS, EndTimeUnixNano: endS,
	}
	if t, _, ok := row.nanos("sent_at"); ok {
		s.Events = append(s.Events, otlpSpanEvent{TimeUnixNano: t, Name: "wardyn.sent"})
	}
	if t, _, ok := row.nanos("answered_at"); ok {
		s.Events = append(s.Events, otlpSpanEvent{TimeUnixNano: t, Name: "wardyn.answered"})
	}

	attrs := baseAttrs(ev)
	var kindAttrs []otlpSpanAttr
	switch {
	case usage != nil:
		s.Name = opChat
		if model != "" {
			s.Name += " " + model
		}
		kindAttrs = usageAttrs(usage, model, row.str("rule_source"), row["stream"] == true)
	case tool != "":
		s.Name = mcpToolsCall + " " + tool
		kindAttrs = []otlpSpanAttr{
			strAttr(attrMCPMethod, mcpToolsCall), strAttr(attrOperationName, opExecuteTool), strAttr(attrToolName, tool),
		}
	default:
		s.Name = row.str("method")
		if s.Name == "" {
			s.Name = "HTTP"
		}
	}
	attrs = httpAttrs(attrs, row, status)
	attrs = append(attrs, kindAttrs...)
	if status >= 400 || ending != egress.CallEndingComplete {
		s.Status = &otlpStatus{Code: statusError}
		attrs = append(attrs, strAttr("error.type", errorType(status, ending)))
	}
	attrs = strFrom(attrs, row, "rule_source", "wardyn.rule_source")
	attrs = strFrom(attrs, row, "ending", "wardyn.call.ending")
	attrs = strFrom(attrs, row, "context", "wardyn.trace.context")
	if usage != nil {
		attrs = strFrom(attrs, usage, "state", "wardyn.usage.state")
		attrs = strFrom(attrs, usage, "reason", "wardyn.usage.reason")
	}
	attrs = identityAttrs(attrs, row)
	s.Attributes = append(attrs, strAttr("wardyn.evidence_source", evidenceSource(ev, row)))
	return s, true
}

// errorType is the call's error.type: its status when 400 or above, else how it ended.
func errorType(status int64, ending string) string {
	switch {
	case status >= 400:
		return strconv.FormatInt(status, 10)
	case ending == egress.CallEndingCut:
		return "cut"
	case ending == egress.CallEndingError:
		return "transport_error"
	case ending == egress.CallEndingRefused:
		return "refused"
	}
	return "_OTHER"
}

// providerName is gen_ai.provider.name for a metered call.
func providerName(vendor, ruleSource string) string {
	switch {
	case ruleSource == "brokered:azure" && vendor == "openai":
		return "azure.ai.openai"
	case ruleSource == "brokered:azure":
		return "azure.ai.inference"
	case vendor == "bedrock":
		return "aws.bedrock"
	case vendor == "anthropic", vendor == "openai", vendor == "ollama":
		return vendor
	}
	return ""
}

// usageAttrs are a metered call's GenAI attributes. Anthropic and Bedrock report cache apart from input, so their
// input is the sum; OpenAI and Ollama input already counts the cache.
func usageAttrs(usage spanRow, requestModel, ruleSource string, stream bool) []otlpSpanAttr {
	attrs := []otlpSpanAttr{strAttr(attrOperationName, opChat)}
	vendor := usage.str("vendor")
	if p := providerName(vendor, ruleSource); p != "" {
		attrs = append(attrs, strAttr(attrProviderName, p))
	}
	if requestModel != "" {
		attrs = append(attrs, strAttr(attrRequestModel, requestModel))
	}
	if m := usage.str("model"); m != "" && m != requestModel {
		attrs = append(attrs, strAttr(attrResponseModel, m))
	}
	if stream {
		attrs = append(attrs, boolAttr(attrRequestStream, true))
	}
	count := func(key string) int64 { n, _ := usage.num(key); return n }
	in, out := count("input_tokens"), count("output_tokens")
	cacheRead, cacheWrite, reasoning := count("cache_read_tokens"), count("cache_write_tokens"), count("reasoning_tokens")
	in, inOK := egress.CallInput(vendor, in, cacheRead, cacheWrite)
	state := usage.str("state")
	if state != "counted" && state != "partial" {
		return attrs
	}
	partial := state == "partial"
	if inOK && (!partial || in > 0) {
		attrs = append(attrs, intAttr(attrInputTokens, in))
	}
	if !partial || out > 0 {
		attrs = append(attrs, intAttr(attrOutputTokens, out))
	}
	for _, c := range []struct {
		key string
		n   int64
	}{{attrCacheReadToks, cacheRead}, {attrCacheWriteToks, cacheWrite}, {attrReasoningToks, reasoning}} {
		if c.n > 0 {
			attrs = append(attrs, intAttr(c.key, c.n))
		}
	}
	return attrs
}
