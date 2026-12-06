// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package sinks_test

import (
	"bytes"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"
	commonpb "go.opentelemetry.io/proto/otlp/common/v1"
	resourcepb "go.opentelemetry.io/proto/otlp/resource/v1"
	tracepb "go.opentelemetry.io/proto/otlp/trace/v1"
	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"

	"github.com/cjohnstoniv/wardyn/internal/audit/sinks"
	"github.com/cjohnstoniv/wardyn/internal/tracectx"
)

var sbxRun = sinks.SandboxSpanRun{
	RunID:   uuid.MustParse("5b0c7a4e-1f2d-4c3b-8a9e-0d1c2b3a4f5e"),
	TraceID: "0af7651916cd43dd8448eb211c80319c",
}

// sbxMask treats every listed value as a registered secret: it masks each one out and reports the masking whole.
func sbxMask(registered ...string) sinks.RunValueMasker {
	return func(_ uuid.UUID, b []byte) ([]byte, bool) {
		out := slices.Clone(b)
		for _, v := range registered {
			out = bytes.ReplaceAll(out, []byte(v), []byte("[masked]"))
		}
		return out, true
	}
}

func sbxTraceBytes() []byte {
	b, _ := hex.DecodeString(sbxRun.TraceID)
	return b
}

var sbxNext uint64

func sbxID() []byte {
	sbxNext++
	id := make([]byte, 8)
	binary.BigEndian.PutUint64(id, 0x1000+sbxNext)
	return id
}

func sbxSpan() *tracepb.Span {
	return &tracepb.Span{TraceId: sbxTraceBytes(), SpanId: sbxID(), Name: "op"}
}

func sbxStr(k, v string) *commonpb.KeyValue {
	return &commonpb.KeyValue{Key: k, Value: &commonpb.AnyValue{Value: &commonpb.AnyValue_StringValue{StringValue: v}}}
}

func sbxAnyStr(v string) *commonpb.AnyValue {
	return &commonpb.AnyValue{Value: &commonpb.AnyValue_StringValue{StringValue: v}}
}

func sbxAttrs(n int) []*commonpb.KeyValue {
	kvs := make([]*commonpb.KeyValue, n)
	for i := range kvs {
		kvs[i] = sbxStr(fmt.Sprintf("k%d", i), "v")
	}
	return kvs
}

// sbxExport is one resource with one scope holding spans.
func sbxExport(spans ...*tracepb.Span) *tracepb.TracesData {
	return &tracepb.TracesData{ResourceSpans: []*tracepb.ResourceSpans{{
		Resource:   &resourcepb.Resource{Attributes: []*commonpb.KeyValue{sbxStr("service.name", "app")}},
		ScopeSpans: []*tracepb.ScopeSpans{{Scope: &commonpb.InstrumentationScope{Name: "lib"}, Spans: spans}},
	}}}
}

func sbxCheck(t *testing.T, td *tracepb.TracesData, mask sinks.RunValueMasker) (sinks.CheckedSpans, error) {
	t.Helper()
	body, err := proto.Marshal(td)
	if err != nil {
		t.Fatal(err)
	}
	return sinks.CheckSandboxSpans(body, sbxRun, mask)
}

func sbxPasses(t *testing.T, td *tracepb.TracesData) sinks.CheckedSpans {
	t.Helper()
	out, err := sbxCheck(t, td, sbxMask())
	if err != nil {
		t.Fatalf("check refused a valid export: %v", err)
	}
	return out
}

func sbxRefused(t *testing.T, td *tracepb.TracesData, label string) {
	t.Helper()
	out, err := sbxCheck(t, td, sbxMask())
	sbxWantLabel(t, out, err, label)
}

func sbxWantLabel(t *testing.T, out sinks.CheckedSpans, err error, label string) {
	t.Helper()
	if !errors.Is(err, sinks.ErrSandboxSpansInvalid) {
		t.Fatalf("%s: err = %v, want ErrSandboxSpansInvalid", label, err)
	}
	if !strings.HasSuffix(err.Error(), ": "+label) {
		t.Fatalf("err = %q, want label %q", err, label)
	}
	if out.Body != nil {
		t.Fatalf("%s: a refusal returned bytes", label)
	}
}

func sbxDecode(t *testing.T, b []byte) *tracepb.TracesData {
	t.Helper()
	td := &tracepb.TracesData{}
	if err := proto.Unmarshal(b, td); err != nil {
		t.Fatal(err)
	}
	return td
}

func sbxKeys(kvs []*commonpb.KeyValue) []string {
	var keys []string
	for _, kv := range kvs {
		keys = append(keys, kv.GetKey())
	}
	return keys
}

func sbxCount(kvs []*commonpb.KeyValue, key string) int {
	return strings.Count(strings.Join(sbxKeys(kvs), "\x00")+"\x00", key+"\x00")
}

func TestCheckSandboxSpans_StampsAndStrips(t *testing.T) {
	sp := sbxSpan()
	sp.Attributes = []*commonpb.KeyValue{sbxStr("WARDYN.Y", "x"), sbxStr("keep", "y")}
	sp.Events = []*tracepb.Span_Event{{Name: "e", Attributes: []*commonpb.KeyValue{sbxStr("wardyn.z", "x"), sbxStr("keep", "y")}}}
	sp.Links = []*tracepb.Span_Link{{TraceId: sbxTraceBytes(), SpanId: sbxID(), Attributes: []*commonpb.KeyValue{sbxStr("wardyn.z", "x"), sbxStr("keep", "y")}}}
	td := sbxExport(sp)
	rs := td.ResourceSpans[0]
	rs.Resource.Attributes = append(rs.Resource.Attributes, sbxStr("wardyn.run_id", "forged"), sbxStr("wardyn.evidence_source", "wardyn"))
	rs.ScopeSpans[0].Scope.Attributes = []*commonpb.KeyValue{sbxStr("wardyn.x", "x"), sbxStr("keep", "y")}
	// A second ResourceSpans without a resource.
	td.ResourceSpans = append(td.ResourceSpans, &tracepb.ResourceSpans{ScopeSpans: []*tracepb.ScopeSpans{{Spans: []*tracepb.Span{sbxSpan()}}}})

	out := sbxPasses(t, td)
	if out.Spans != 2 {
		t.Errorf("Spans = %d, want 2", out.Spans)
	}
	got := sbxDecode(t, out.Body)
	for i, r := range got.ResourceSpans {
		attrs := r.GetResource().GetAttributes()
		if sbxCount(attrs, "wardyn.run_id") != 1 || sbxCount(attrs, "wardyn.evidence_source") != 1 {
			t.Errorf("resource %d keys = %v, want one run_id and one evidence_source", i, sbxKeys(attrs))
		}
		for _, kv := range attrs {
			switch kv.Key {
			case "wardyn.run_id":
				if kv.Value.GetStringValue() != sbxRun.RunID.String() {
					t.Errorf("resource %d run_id = %q, want the run's", i, kv.Value.GetStringValue())
				}
			case "wardyn.evidence_source":
				if kv.Value.GetStringValue() != "sandbox" {
					t.Errorf("resource %d evidence_source = %q, want sandbox", i, kv.Value.GetStringValue())
				}
			}
		}
	}
	first := got.ResourceSpans[0]
	if k := sbxKeys(first.ScopeSpans[0].Scope.Attributes); !slices.Equal(k, []string{"keep"}) {
		t.Errorf("scope keys = %v, want [keep]", k)
	}
	gsp := first.ScopeSpans[0].Spans[0]
	for name, kvs := range map[string][]*commonpb.KeyValue{"span": gsp.Attributes, "event": gsp.Events[0].Attributes, "link": gsp.Links[0].Attributes} {
		if k := sbxKeys(kvs); !slices.Equal(k, []string{"keep"}) {
			t.Errorf("%s keys = %v, want [keep]", name, k)
		}
	}
	again, err := sbxCheck(t, td, sbxMask())
	if err != nil || !bytes.Equal(again.Body, out.Body) {
		t.Errorf("a second call differs from the first (err %v)", err)
	}
}

func TestCheckSandboxSpans_ReservedNames(t *testing.T) {
	for _, name := range []string{"wardynd", "Wardyn-proxy"} {
		td := sbxExport(sbxSpan())
		td.ResourceSpans[0].Resource.Attributes = []*commonpb.KeyValue{sbxStr("service.name", name)}
		sbxRefused(t, td, "reserved_name")
	}
	td := sbxExport(sbxSpan())
	td.ResourceSpans[0].ScopeSpans[0].Scope.Name = "wardynd"
	sbxRefused(t, td, "reserved_name")

	ok := sbxExport(sbxSpan())
	ok.ResourceSpans[0].Resource.Attributes = []*commonpb.KeyValue{sbxStr("service.name", "my-wardyn-app")}
	ok.ResourceSpans[0].ScopeSpans[0].Scope.Name = "my-wardyn-lib"
	sbxPasses(t, ok)
}

func TestCheckSandboxSpans_ReservedConfiguredServiceName(t *testing.T) {
	run := sbxRun
	run.ReservedServiceName = "agents-prod"
	check := func(name string) error {
		td := sbxExport(sbxSpan())
		td.ResourceSpans[0].Resource.Attributes = []*commonpb.KeyValue{sbxStr("service.name", name)}
		body, err := proto.Marshal(td)
		if err != nil {
			t.Fatal(err)
		}
		_, err = sinks.CheckSandboxSpans(body, run, sbxMask())
		return err
	}
	for _, name := range []string{"agents-prod", "AGENTS-PROD"} {
		if err := check(name); !errors.Is(err, sinks.ErrSandboxSpansInvalid) || !strings.HasSuffix(err.Error(), ": reserved_name") {
			t.Errorf("service.name %q: err = %v, want reserved_name", name, err)
		}
	}
	// Per relay: only the receiving replica's own name is reserved, and a longer name is another name.
	for _, name := range []string{"agents-prod-app", "agents-old"} {
		if err := check(name); err != nil {
			t.Errorf("service.name %q: err = %v, want accepted", name, err)
		}
	}
	// Without a configured name the export is checked as before.
	td := sbxExport(sbxSpan())
	td.ResourceSpans[0].Resource.Attributes = []*commonpb.KeyValue{sbxStr("service.name", "agents-prod")}
	sbxPasses(t, td)
}

// A look-alike of the configured service name is the same name: padded, with an invisible character, with a
// non-ASCII dash, in full-width letters. A service.name that is not a string is refused whatever it holds.
func TestCheckSandboxSpans_ReservedServiceNameIsNormalised(t *testing.T) {
	run := sbxRun
	run.ReservedServiceName = "agents-prod"
	check := func(v *commonpb.AnyValue) error {
		td := sbxExport(sbxSpan())
		td.ResourceSpans[0].Resource.Attributes = []*commonpb.KeyValue{{Key: "service.name", Value: v}}
		body, err := proto.Marshal(td)
		if err != nil {
			t.Fatal(err)
		}
		_, err = sinks.CheckSandboxSpans(body, run, sbxMask())
		return err
	}
	str := func(s string) *commonpb.AnyValue {
		return &commonpb.AnyValue{Value: &commonpb.AnyValue_StringValue{StringValue: s}}
	}
	for name, v := range map[string]string{
		"leading space":     " agents-prod",
		"trailing tab":      "agents-prod\t",
		"no-break space":    "agents-prod\u00a0",
		"zero-width space":  "agents\u200b-prod",
		"byte order mark":   "\ufeffagents-prod",
		"non-ASCII hyphen":  "agents\u2010prod",
		"non-breaking dash": "agents\u2011prod",
		"minus sign dash":   "agents\u2212prod",
		"full-width":        "\uff41gents-prod",
		"mixed case":        "Agents-PROD",
	} {
		if err := check(str(v)); !errors.Is(err, sinks.ErrSandboxSpansInvalid) || !strings.HasSuffix(err.Error(), ": reserved_name") {
			t.Errorf("%s (%q): err = %v, want reserved_name", name, v, err)
		}
	}
	for name, v := range map[string]*commonpb.AnyValue{
		"array": {Value: &commonpb.AnyValue_ArrayValue{ArrayValue: &commonpb.ArrayValue{Values: []*commonpb.AnyValue{str("agents-prod")}}}},
		"list":  {Value: &commonpb.AnyValue_KvlistValue{KvlistValue: &commonpb.KeyValueList{Values: []*commonpb.KeyValue{sbxStr("a", "b")}}}},
		"int":   {Value: &commonpb.AnyValue_IntValue{IntValue: 7}},
		"bool":  {Value: &commonpb.AnyValue_BoolValue{BoolValue: true}},
		"bytes": {Value: &commonpb.AnyValue_BytesValue{BytesValue: []byte("agents-prod")}},
		"unset": {},
		"nil":   nil,
	} {
		// Bytes are refused earlier, by their own label; the rest by the reserved-name check.
		if err := check(v); !errors.Is(err, sinks.ErrSandboxSpansInvalid) {
			t.Errorf("non-string %s: err = %v, want a refusal", name, err)
		}
	}
	// A different name stays a different name, and so does an inner space.
	for _, v := range []string{"agents prod", "agents-prod-app", "app", "my-wardyn-app"} {
		if err := check(str(v)); err != nil {
			t.Errorf("service.name %q: err = %v, want accepted", v, err)
		}
	}
}

func TestCheckSandboxSpans_KeepsTheAppResource(t *testing.T) {
	run := sbxRun
	run.ReservedServiceName = "agents-prod"
	td := sbxExport(sbxSpan())
	td.ResourceSpans[0].Resource.Attributes = []*commonpb.KeyValue{sbxStr("service.name", "app"), sbxStr("k8s.pod.name", "mine")}
	body, err := proto.Marshal(td)
	if err != nil {
		t.Fatal(err)
	}
	out, err := sinks.CheckSandboxSpans(body, run, sbxMask())
	if err != nil {
		t.Fatal(err)
	}
	got := sbxKeys(sbxDecode(t, out.Body).ResourceSpans[0].Resource.Attributes)
	want := []string{"service.name", "k8s.pod.name", "wardyn.run_id", "wardyn.evidence_source"}
	if !slices.Equal(got, want) {
		t.Errorf("relayed resource keys = %v, want %v", got, want)
	}
}

func TestCheckSandboxSpans_OtherTraceRefused(t *testing.T) {
	bad := sbxSpan()
	bad.TraceId = bytes.Repeat([]byte{7}, 16)
	out, err := sbxCheck(t, sbxExport(sbxSpan(), bad, sbxSpan()), sbxMask())
	if !errors.Is(err, sinks.ErrSandboxSpansOtherTrace) {
		t.Fatalf("err = %v, want ErrSandboxSpansOtherTrace", err)
	}
	if out.Body != nil {
		t.Error("a refusal returned bytes")
	}
}

func TestCheckSandboxSpans_IDs(t *testing.T) {
	runSpan, _ := hex.DecodeString(tracectx.RunSpanID(sbxRun.TraceID, sbxRun.RunID))
	tests := []struct {
		name, label string
		edit        func(*tracepb.Span)
	}{
		{"zero span id", "bad_span_id", func(s *tracepb.Span) { s.SpanId = make([]byte, 8) }},
		{"7-byte span id", "bad_span_id", func(s *tracepb.Span) { s.SpanId = sbxID()[:7] }},
		{"missing span id", "bad_span_id", func(s *tracepb.Span) { s.SpanId = nil }},
		{"run span id", "bad_span_id", func(s *tracepb.Span) { s.SpanId = runSpan }},
		{"4-byte parent", "bad_parent_id", func(s *tracepb.Span) { s.ParentSpanId = []byte{1, 2, 3, 4} }},
		{"zero parent", "bad_parent_id", func(s *tracepb.Span) { s.ParentSpanId = make([]byte, 8) }},
		{"15-byte link trace id", "bad_link", func(s *tracepb.Span) {
			s.Links = []*tracepb.Span_Link{{TraceId: bytes.Repeat([]byte{1}, 15), SpanId: sbxID()}}
		}},
		{"zero link span id", "bad_link", func(s *tracepb.Span) {
			s.Links = []*tracepb.Span_Link{{TraceId: sbxTraceBytes(), SpanId: make([]byte, 8)}}
		}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			sp := sbxSpan()
			tc.edit(sp)
			sbxRefused(t, sbxExport(sp), tc.label)
		})
	}
	sp := sbxSpan()
	sp.ParentSpanId = runSpan
	sbxPasses(t, sbxExport(sp))
}

func sbxSpans(n int) []*tracepb.Span {
	spans := make([]*tracepb.Span, n)
	for i := range spans {
		spans[i] = sbxSpan()
	}
	return spans
}

func sbxLongString(n int) string { return strings.Repeat("a", n) }

// sbxNested is an attribute value that is depth levels of array around a string.
func sbxNested(depth int) *commonpb.AnyValue {
	v := sbxAnyStr("leaf")
	for i := 1; i < depth; i++ {
		v = &commonpb.AnyValue{Value: &commonpb.AnyValue_ArrayValue{ArrayValue: &commonpb.ArrayValue{Values: []*commonpb.AnyValue{v}}}}
	}
	return v
}

func TestCheckSandboxSpans_Limits(t *testing.T) {
	spanWith := func(edit func(*tracepb.Span)) *tracepb.TracesData {
		sp := sbxSpan()
		edit(sp)
		return sbxExport(sp)
	}
	resources := func(n int) *tracepb.TracesData {
		td := &tracepb.TracesData{}
		for range n {
			td.ResourceSpans = append(td.ResourceSpans, sbxExport(sbxSpan()).ResourceSpans[0])
		}
		return td
	}
	scopes := func(n int) *tracepb.TracesData {
		td := sbxExport()
		td.ResourceSpans[0].ScopeSpans = nil
		for range n {
			td.ResourceSpans[0].ScopeSpans = append(td.ResourceSpans[0].ScopeSpans, &tracepb.ScopeSpans{Spans: sbxSpans(1)})
		}
		return td
	}
	attrsOn := map[string]func(n int) *tracepb.TracesData{
		"resource": func(n int) *tracepb.TracesData {
			td := sbxExport(sbxSpan())
			td.ResourceSpans[0].Resource.Attributes = sbxAttrs(n)
			return td
		},
		"scope": func(n int) *tracepb.TracesData {
			td := sbxExport(sbxSpan())
			td.ResourceSpans[0].ScopeSpans[0].Scope.Attributes = sbxAttrs(n)
			return td
		},
		"span": func(n int) *tracepb.TracesData { return spanWith(func(s *tracepb.Span) { s.Attributes = sbxAttrs(n) }) },
		"event": func(n int) *tracepb.TracesData {
			return spanWith(func(s *tracepb.Span) { s.Events = []*tracepb.Span_Event{{Attributes: sbxAttrs(n)}} })
		},
		"link": func(n int) *tracepb.TracesData {
			return spanWith(func(s *tracepb.Span) {
				s.Links = []*tracepb.Span_Link{{TraceId: sbxTraceBytes(), SpanId: sbxID(), Attributes: sbxAttrs(n)}}
			})
		},
	}
	for owner, build := range attrsOn {
		sbxPasses(t, build(128))
		t.Run("attributes on "+owner, func(t *testing.T) { sbxRefused(t, build(129), "too_many_attributes") })
	}

	type row struct {
		name, label string
		at, past    *tracepb.TracesData
	}
	events := func(n int) *tracepb.TracesData {
		return spanWith(func(s *tracepb.Span) { s.Events = slices.Repeat([]*tracepb.Span_Event{{Name: "e"}}, n) })
	}
	links := func(n int) *tracepb.TracesData {
		return spanWith(func(s *tracepb.Span) {
			s.Links = slices.Repeat([]*tracepb.Span_Link{{TraceId: sbxTraceBytes(), SpanId: sbxID()}}, n)
		})
	}
	valueTD := func(v *commonpb.AnyValue) *tracepb.TracesData {
		return spanWith(func(s *tracepb.Span) { s.Attributes = []*commonpb.KeyValue{{Key: "k", Value: v}} })
	}
	arr := func(n int) *commonpb.AnyValue {
		vals := make([]*commonpb.AnyValue, n)
		for i := range vals {
			vals[i] = sbxAnyStr("x")
		}
		return &commonpb.AnyValue{Value: &commonpb.AnyValue_ArrayValue{ArrayValue: &commonpb.ArrayValue{Values: vals}}}
	}
	kvl := func(n int) *commonpb.AnyValue {
		return &commonpb.AnyValue{Value: &commonpb.AnyValue_KvlistValue{KvlistValue: &commonpb.KeyValueList{Values: sbxAttrs(n)}}}
	}
	long := func(n int) string { return sbxLongString(n) }
	rows := []row{
		{"resource_spans", "too_many_resources", resources(64), resources(65)},
		{"spans", "span_count", sbxExport(sbxSpans(2048)...), sbxExport(sbxSpans(2049)...)},
		{"scopes", "too_many_scopes", scopes(1024), scopes(1025)},
		{"events per span", "too_many_events", events(128), events(129)},
		{"links per span", "too_many_links", links(128), links(129)},
		{"value depth", "value_too_deep", valueTD(sbxNested(4)), valueTD(sbxNested(5))},
		{"array width", "value_too_wide", valueTD(arr(128)), valueTD(arr(129))},
		{"kvlist width", "value_too_wide", valueTD(kvl(128)), valueTD(kvl(129))},
		{"string value", "string_too_long", valueTD(sbxAnyStr(long(16384))), valueTD(sbxAnyStr(long(16385)))},
		{"attribute key", "string_too_long",
			spanWith(func(s *tracepb.Span) { s.Attributes = []*commonpb.KeyValue{sbxStr(long(16384), "v")} }),
			spanWith(func(s *tracepb.Span) { s.Attributes = []*commonpb.KeyValue{sbxStr(long(16385), "v")} })},
		{"span name", "string_too_long",
			spanWith(func(s *tracepb.Span) { s.Name = long(16384) }), spanWith(func(s *tracepb.Span) { s.Name = long(16385) })},
		{"trace_state", "string_too_long",
			spanWith(func(s *tracepb.Span) { s.TraceState = long(16384) }), spanWith(func(s *tracepb.Span) { s.TraceState = long(16385) })},
		{"status message", "string_too_long",
			spanWith(func(s *tracepb.Span) { s.Status = &tracepb.Status{Message: long(16384)} }),
			spanWith(func(s *tracepb.Span) { s.Status = &tracepb.Status{Message: long(16385)} })},
	}
	// 32768 key-value pairs and 32768 events plus links across the request, exactly.
	// The resource's own service.name is one pair, so trimming one leaves exactly 32768.
	pairs := func(trim int) *tracepb.TracesData {
		ss := sbxSpans(256)
		for _, s := range ss {
			s.Attributes = sbxAttrs(128)
		}
		ss[0].Attributes = ss[0].Attributes[:128-trim]
		return sbxExport(ss...)
	}
	evLinks := func(spans, events int) *tracepb.TracesData {
		ss := sbxSpans(spans)
		for _, s := range ss {
			s.Events = slices.Repeat([]*tracepb.Span_Event{{Name: "e"}}, events)
		}
		return sbxExport(ss...)
	}
	rows = append(rows,
		row{"pairs across the request", "too_many_attributes", pairs(1), pairs(0)},
		row{"events across the request", "too_many_events", evLinks(256, 128), evLinks(257, 128)})
	for _, r := range rows {
		t.Run(r.name, func(t *testing.T) {
			sbxPasses(t, r.at)
			sbxRefused(t, r.past, r.label)
		})
	}
	t.Run("zero spans", func(t *testing.T) { sbxRefused(t, sbxExport(), "span_count") })
	t.Run("no resource spans", func(t *testing.T) { sbxRefused(t, &tracepb.TracesData{}, "span_count") })
}

func TestCheckSandboxSpans_NotProtobuf(t *testing.T) {
	bodies := map[string][]byte{
		"json":   []byte(`{"resourceSpans":[{"scopeSpans":[{"spans":[{"name":"BODYMARKER"}]}]}]}`),
		"random": append([]byte{0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff}, "BODYMARKER"...),
		"cut":    {0x0a, 0x7f, 'B', 'O'},
	}
	for name, body := range bodies {
		t.Run(name, func(t *testing.T) {
			out, err := sinks.CheckSandboxSpans(body, sbxRun, sbxMask())
			sbxWantLabel(t, out, err, "not_protobuf")
			if strings.Contains(err.Error(), "BODYMARKER") {
				t.Errorf("error %q holds the body", err)
			}
		})
	}
	t.Run("wrong wire type on a known field", func(t *testing.T) {
		// resource_spans (field 1) as a varint.
		body := protowire.AppendVarint(protowire.AppendTag(nil, 1, protowire.VarintType), 5)
		out, err := sinks.CheckSandboxSpans(body, sbxRun, sbxMask())
		sbxWantLabel(t, out, err, "not_protobuf")
	})
	t.Run("group", func(t *testing.T) {
		body := protowire.AppendTag(nil, 999, protowire.StartGroupType)
		body = protowire.AppendTag(body, 999, protowire.EndGroupType)
		out, err := sinks.CheckSandboxSpans(body, sbxRun, sbxMask())
		sbxWantLabel(t, out, err, "not_protobuf")
	})
}

const sbxUnknownMarker = "UNKNOWNMARKER"

func sbxUnknown() []byte {
	b := protowire.AppendTag(nil, 999, protowire.BytesType)
	b = protowire.AppendString(b, sbxUnknownMarker)
	b = protowire.AppendTag(b, 999, protowire.VarintType)
	return protowire.AppendVarint(b, 12345)
}

func TestCheckSandboxSpans_UnknownFieldsNeverRelayed(t *testing.T) {
	sp := sbxSpan()
	sp.Links = []*tracepb.Span_Link{{TraceId: sbxTraceBytes(), SpanId: sbxID()}}
	sp.Status = &tracepb.Status{Message: "ok"}
	inner := sbxAnyStr("in")
	sp.Attributes = []*commonpb.KeyValue{
		sbxStr("plain", "v"),
		{Key: "list", Value: &commonpb.AnyValue{Value: &commonpb.AnyValue_KvlistValue{KvlistValue: &commonpb.KeyValueList{
			Values: []*commonpb.KeyValue{{Key: "inner", Value: inner}},
		}}}},
	}
	td := sbxExport(sp)
	rs := td.ResourceSpans[0]
	for _, m := range []proto.Message{td, rs, rs.Resource, sp, sp.Links[0], sp.Status, sp.Attributes[0], inner} {
		m.ProtoReflect().SetUnknown(sbxUnknown())
	}
	body, err := proto.Marshal(td)
	if err != nil || !bytes.Contains(body, []byte(sbxUnknownMarker)) {
		t.Fatalf("test setup: the input must carry the marker (err %v)", err)
	}
	out, err := sinks.CheckSandboxSpans(body, sbxRun, sbxMask())
	if err != nil {
		t.Fatalf("an export with unknown fields was refused: %v", err)
	}
	if bytes.Contains(out.Body, []byte(sbxUnknownMarker)) {
		t.Error("the output holds the unknown field's bytes")
	}
	if where := sbxUnknownIn(sbxDecode(t, out.Body).ProtoReflect()); where != "" {
		t.Errorf("the output carries unknown fields on %s", where)
	}
}

// sbxUnknownIn names the first message under m that holds unknown fields, else "".
func sbxUnknownIn(m protoreflect.Message) string {
	if len(m.GetUnknown()) != 0 {
		return string(m.Descriptor().FullName())
	}
	var found string
	m.Range(func(fd protoreflect.FieldDescriptor, v protoreflect.Value) bool {
		switch {
		case fd.IsList() && fd.Message() != nil:
			for i := range v.List().Len() {
				if found = sbxUnknownIn(v.List().Get(i).Message()); found != "" {
					return false
				}
			}
		case fd.Message() != nil && !fd.IsMap():
			found = sbxUnknownIn(v.Message())
		}
		return found == ""
	})
	return found
}

func TestCheckSandboxSpans_EntityRefsNotRelayed(t *testing.T) {
	td := sbxExport(sbxSpan())
	td.ResourceSpans[0].Resource.EntityRefs = []*commonpb.EntityRef{{Type: "ENTITYMARKER", IdKeys: []string{"REGISTEREDSECRET"}}}
	out, err := sbxCheck(t, td, sbxMask("REGISTEREDSECRET"))
	if err != nil {
		t.Fatalf("entity refs refused: %v", err)
	}
	if n := len(sbxDecode(t, out.Body).ResourceSpans[0].Resource.EntityRefs); n != 0 {
		t.Errorf("%d entity refs relayed", n)
	}
	for _, v := range []string{"ENTITYMARKER", "REGISTEREDSECRET"} {
		if bytes.Contains(out.Body, []byte(v)) {
			t.Errorf("the output holds %q", v)
		}
	}
}

func TestCheckSandboxSpans_Strindex(t *testing.T) {
	val := sbxSpan()
	val.Attributes = []*commonpb.KeyValue{{Key: "k", Value: &commonpb.AnyValue{Value: &commonpb.AnyValue_StringValueStrindex{StringValueStrindex: 1}}}}
	sbxRefused(t, sbxExport(val), "strindex")
	key := sbxSpan()
	key.Attributes = []*commonpb.KeyValue{{Key: "k", KeyStrindex: 1, Value: sbxAnyStr("v")}}
	sbxRefused(t, sbxExport(key), "strindex")
}

func TestCheckSandboxSpans_BytesValueRefused(t *testing.T) {
	sp := sbxSpan()
	sp.Attributes = []*commonpb.KeyValue{{Key: "k", Value: &commonpb.AnyValue{Value: &commonpb.AnyValue_BytesValue{BytesValue: []byte("x")}}}}
	sbxRefused(t, sbxExport(sp), "bytes_value")
}

func TestCheckSandboxSpans_BadEnum(t *testing.T) {
	kind := sbxSpan()
	kind.Kind = 9
	sbxRefused(t, sbxExport(kind), "bad_enum")
	code := sbxSpan()
	code.Status = &tracepb.Status{Code: 7}
	sbxRefused(t, sbxExport(code), "bad_enum")
	ok := sbxSpan()
	ok.Kind, ok.Status = tracepb.Span_SPAN_KIND_CONSUMER, &tracepb.Status{Code: tracepb.Status_STATUS_CODE_ERROR}
	sbxPasses(t, sbxExport(ok))
}

func TestCheckSandboxSpans_WorkBound(t *testing.T) {
	sp := sbxSpan()
	sp.Attributes = make([]*commonpb.KeyValue, 300000)
	for i := range sp.Attributes {
		sp.Attributes[i] = &commonpb.KeyValue{}
	}
	body, err := proto.Marshal(sbxExport(sp))
	if err != nil {
		t.Fatal(err)
	}
	mask := sbxMask()
	out, err := sinks.CheckSandboxSpans(body, sbxRun, mask)
	sbxWantLabel(t, out, err, "too_much_work")
	allocs := testing.AllocsPerRun(5, func() { _, _ = sinks.CheckSandboxSpans(body, sbxRun, mask) })
	if allocs >= 64 {
		t.Errorf("a refused work-bound export cost %.0f allocations, want under 64", allocs)
	}
	deep := sbxSpan()
	deep.Attributes = []*commonpb.KeyValue{{Key: "k", Value: sbxNested(40)}}
	sbxRefused(t, sbxExport(deep), "value_too_deep")
}

func TestCheckSandboxSpans_AggregateCaps(t *testing.T) {
	// 256 spans of 128 attributes is 32768 pairs; one more on a 257th span is one past, each span under 129.
	pairs := sbxSpans(300)
	for i, s := range pairs {
		switch {
		case i < 256:
			s.Attributes = sbxAttrs(128)
		case i == 256:
			s.Attributes = sbxAttrs(1)
		}
	}
	sbxRefused(t, sbxExport(pairs...), "too_many_attributes")

	scopes := sbxExport()
	for range 1025 {
		scopes.ResourceSpans[0].ScopeSpans = append(scopes.ResourceSpans[0].ScopeSpans, &tracepb.ScopeSpans{Spans: sbxSpans(1)})
	}
	sbxRefused(t, scopes, "too_many_scopes")

	evl := sbxSpans(300)
	for _, s := range evl {
		s.Events = slices.Repeat([]*tracepb.Span_Event{{Name: "e"}}, 55)
		s.Links = slices.Repeat([]*tracepb.Span_Link{{TraceId: sbxTraceBytes(), SpanId: sbxID()}}, 55)
	}
	sbxRefused(t, sbxExport(evl...), "too_many_events")
}

// sbxPinnedFields is the step 4 table of the spec, one entry per field of the pinned schema reachable from TracesData.
var sbxPinnedFields = []string{
	"opentelemetry.proto.trace.v1.TracesData.resource_spans",
	"opentelemetry.proto.trace.v1.ResourceSpans.resource",
	"opentelemetry.proto.trace.v1.ResourceSpans.scope_spans",
	"opentelemetry.proto.trace.v1.ResourceSpans.schema_url",
	"opentelemetry.proto.resource.v1.Resource.attributes",
	"opentelemetry.proto.resource.v1.Resource.dropped_attributes_count",
	"opentelemetry.proto.resource.v1.Resource.entity_refs",
	"opentelemetry.proto.trace.v1.ScopeSpans.scope",
	"opentelemetry.proto.trace.v1.ScopeSpans.spans",
	"opentelemetry.proto.trace.v1.ScopeSpans.schema_url",
	"opentelemetry.proto.common.v1.InstrumentationScope.name",
	"opentelemetry.proto.common.v1.InstrumentationScope.version",
	"opentelemetry.proto.common.v1.InstrumentationScope.attributes",
	"opentelemetry.proto.common.v1.InstrumentationScope.dropped_attributes_count",
	"opentelemetry.proto.trace.v1.Span.trace_id",
	"opentelemetry.proto.trace.v1.Span.span_id",
	"opentelemetry.proto.trace.v1.Span.parent_span_id",
	"opentelemetry.proto.trace.v1.Span.trace_state",
	"opentelemetry.proto.trace.v1.Span.name",
	"opentelemetry.proto.trace.v1.Span.flags",
	"opentelemetry.proto.trace.v1.Span.start_time_unix_nano",
	"opentelemetry.proto.trace.v1.Span.end_time_unix_nano",
	"opentelemetry.proto.trace.v1.Span.dropped_attributes_count",
	"opentelemetry.proto.trace.v1.Span.dropped_events_count",
	"opentelemetry.proto.trace.v1.Span.dropped_links_count",
	"opentelemetry.proto.trace.v1.Span.kind",
	"opentelemetry.proto.trace.v1.Span.attributes",
	"opentelemetry.proto.trace.v1.Span.events",
	"opentelemetry.proto.trace.v1.Span.links",
	"opentelemetry.proto.trace.v1.Span.status",
	"opentelemetry.proto.trace.v1.Status.message",
	"opentelemetry.proto.trace.v1.Status.code",
	"opentelemetry.proto.trace.v1.Span.Event.time_unix_nano",
	"opentelemetry.proto.trace.v1.Span.Event.dropped_attributes_count",
	"opentelemetry.proto.trace.v1.Span.Event.name",
	"opentelemetry.proto.trace.v1.Span.Event.attributes",
	"opentelemetry.proto.trace.v1.Span.Link.trace_id",
	"opentelemetry.proto.trace.v1.Span.Link.span_id",
	"opentelemetry.proto.trace.v1.Span.Link.trace_state",
	"opentelemetry.proto.trace.v1.Span.Link.flags",
	"opentelemetry.proto.trace.v1.Span.Link.dropped_attributes_count",
	"opentelemetry.proto.trace.v1.Span.Link.attributes",
	"opentelemetry.proto.common.v1.KeyValue.key",
	"opentelemetry.proto.common.v1.KeyValue.value",
	"opentelemetry.proto.common.v1.KeyValue.key_strindex",
	"opentelemetry.proto.common.v1.AnyValue.string_value",
	"opentelemetry.proto.common.v1.AnyValue.bool_value",
	"opentelemetry.proto.common.v1.AnyValue.int_value",
	"opentelemetry.proto.common.v1.AnyValue.double_value",
	"opentelemetry.proto.common.v1.AnyValue.array_value",
	"opentelemetry.proto.common.v1.AnyValue.kvlist_value",
	"opentelemetry.proto.common.v1.AnyValue.bytes_value",
	"opentelemetry.proto.common.v1.AnyValue.string_value_strindex",
	"opentelemetry.proto.common.v1.ArrayValue.values",
	"opentelemetry.proto.common.v1.KeyValueList.values",
	// EntityRef: every field, never read; cleared with entity_refs.
	"opentelemetry.proto.common.v1.EntityRef.schema_url",
	"opentelemetry.proto.common.v1.EntityRef.type",
	"opentelemetry.proto.common.v1.EntityRef.id_keys",
	"opentelemetry.proto.common.v1.EntityRef.description_keys",
}

func TestCheckSandboxSpans_EveryPinnedFieldHandled(t *testing.T) {
	seen := map[protoreflect.FullName]bool{}
	var fields []string
	var walk func(md protoreflect.MessageDescriptor)
	walk = func(md protoreflect.MessageDescriptor) {
		if seen[md.FullName()] {
			return
		}
		seen[md.FullName()] = true
		for i := range md.Fields().Len() {
			fd := md.Fields().Get(i)
			fields = append(fields, string(fd.FullName()))
			if fd.Message() != nil {
				walk(fd.Message())
			}
		}
	}
	walk((*tracepb.TracesData)(nil).ProtoReflect().Descriptor())
	slices.Sort(fields)
	want := slices.Clone(sbxPinnedFields)
	slices.Sort(want)
	for _, f := range fields {
		if !slices.Contains(want, f) {
			t.Errorf("field %s is in the schema and not in the handling table: handle it in CheckSandboxSpans and add it here", f)
		}
	}
	for _, f := range want {
		if !slices.Contains(fields, f) {
			t.Errorf("field %s is in the handling table and not in the schema", f)
		}
	}
}

func TestCheckSandboxSpans_NumbersChecked(t *testing.T) {
	start := sbxSpan()
	start.StartTimeUnixNano = 1700000000000000000
	dropped := sbxSpan()
	dropped.DroppedLinksCount = 7
	tests := map[string]struct {
		sp     *tracepb.Span
		secret string
	}{
		"start time":    {start, "1700000000000000000"},
		"dropped links": {dropped, "7"},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			_, err := sbxCheck(t, sbxExport(tc.sp), sbxMask(tc.secret))
			if !errors.Is(err, sinks.ErrSandboxSpansHoldSecret) {
				t.Fatalf("err = %v, want ErrSandboxSpansHoldSecret", err)
			}
		})
	}
}

// sbxSecretCases places a registered value, one case each, in a place a decoded export holds a string, number or id.
func sbxSecretCases() map[string]struct {
	td     *tracepb.TracesData
	secret string
} {
	const s = "SECRETVALUE"
	type c = struct {
		td     *tracepb.TracesData
		secret string
	}
	spanWith := func(edit func(*tracepb.Span)) *tracepb.TracesData {
		sp := sbxSpan()
		edit(sp)
		return sbxExport(sp)
	}
	kv := func(v *commonpb.AnyValue) []*commonpb.KeyValue { return []*commonpb.KeyValue{{Key: "k", Value: v}} }
	linkID := bytes.Repeat([]byte{0xab}, 8)
	return map[string]c{
		"attribute value": {spanWith(func(sp *tracepb.Span) { sp.Attributes = []*commonpb.KeyValue{sbxStr("k", s)} }), s},
		"attribute key":   {spanWith(func(sp *tracepb.Span) { sp.Attributes = []*commonpb.KeyValue{sbxStr(s, "v")} }), s},
		"span name":       {spanWith(func(sp *tracepb.Span) { sp.Name = s }), s},
		"nested kvlist value": {spanWith(func(sp *tracepb.Span) {
			sp.Attributes = kv(&commonpb.AnyValue{Value: &commonpb.AnyValue_KvlistValue{KvlistValue: &commonpb.KeyValueList{Values: []*commonpb.KeyValue{sbxStr("in", s)}}}})
		}), s},
		"array entry": {spanWith(func(sp *tracepb.Span) {
			sp.Attributes = kv(&commonpb.AnyValue{Value: &commonpb.AnyValue_ArrayValue{ArrayValue: &commonpb.ArrayValue{Values: []*commonpb.AnyValue{sbxAnyStr("a"), sbxAnyStr(s)}}}})
		}), s},
		"status message": {spanWith(func(sp *tracepb.Span) { sp.Status = &tracepb.Status{Message: s} }), s},
		"trace_state":    {spanWith(func(sp *tracepb.Span) { sp.TraceState = s }), s},
		"event name":     {spanWith(func(sp *tracepb.Span) { sp.Events = []*tracepb.Span_Event{{Name: s}} }), s},
		"link attribute": {spanWith(func(sp *tracepb.Span) {
			sp.Links = []*tracepb.Span_Link{{TraceId: sbxTraceBytes(), SpanId: sbxID(), Attributes: []*commonpb.KeyValue{sbxStr("k", s)}}}
		}), s},
		"schema_url": {func() *tracepb.TracesData {
			td := sbxExport(sbxSpan())
			td.ResourceSpans[0].SchemaUrl = s
			return td
		}(), s},
		"int_value": {spanWith(func(sp *tracepb.Span) {
			sp.Attributes = kv(&commonpb.AnyValue{Value: &commonpb.AnyValue_IntValue{IntValue: 4242424242}})
		}), "4242424242"},
		"link span id": {spanWith(func(sp *tracepb.Span) {
			sp.Links = []*tracepb.Span_Link{{TraceId: sbxTraceBytes(), SpanId: linkID}}
		}), hex.EncodeToString(linkID)},
	}
}

func TestCheckSandboxSpans_SecretInDecodedValues(t *testing.T) {
	for name, tc := range sbxSecretCases() {
		t.Run(name, func(t *testing.T) {
			out, err := sbxCheck(t, tc.td, sbxMask(tc.secret))
			if !errors.Is(err, sinks.ErrSandboxSpansHoldSecret) {
				t.Fatalf("err = %v, want ErrSandboxSpansHoldSecret", err)
			}
			if out.Body != nil {
				t.Error("a refusal returned bytes")
			}
			// The same export passes when nothing is registered.
			sbxPasses(t, tc.td)
		})
	}
	partial := func(_ uuid.UUID, b []byte) ([]byte, bool) { return b, false }
	_, err := sbxCheck(t, sbxExport(sbxSpan()), partial)
	if !errors.Is(err, sinks.ErrSandboxSpansUnchecked) {
		t.Errorf("a masker answering not-whole: err = %v, want ErrSandboxSpansUnchecked", err)
	}
	if _, err := sbxCheck(t, sbxExport(sbxSpan()), nil); !errors.Is(err, sinks.ErrSandboxSpansUnchecked) {
		t.Errorf("a nil masker: err = %v, want ErrSandboxSpansUnchecked", err)
	}
	body, _ := proto.Marshal(sbxExport(sbxSpan()))
	bad := sbxRun
	bad.TraceID = "00000000000000000000000000000000"
	if _, err := sinks.CheckSandboxSpans(body, bad, sbxMask()); !errors.Is(err, sinks.ErrSandboxSpansUnchecked) {
		t.Errorf("an invalid trace id: err = %v, want ErrSandboxSpansUnchecked", err)
	}
}

func TestCheckSandboxSpans_ErrorsCarryNoContent(t *testing.T) {
	const m = "PLANTEDMARKER"
	named := func(edit func(*tracepb.Span)) *tracepb.TracesData {
		sp := sbxSpan()
		sp.Name = m
		sp.Attributes = []*commonpb.KeyValue{sbxStr(m, m)}
		edit(sp)
		return sbxExport(sp)
	}
	cases := map[string]*tracepb.TracesData{
		"bad span id": named(func(s *tracepb.Span) { s.SpanId = nil }),
		"bad parent":  named(func(s *tracepb.Span) { s.ParentSpanId = []byte{1} }),
		"bad link":    named(func(s *tracepb.Span) { s.Links = []*tracepb.Span_Link{{SpanId: sbxID()}} }),
		"bad enum":    named(func(s *tracepb.Span) { s.Kind = 9 }),
		"other trace": named(func(s *tracepb.Span) { s.TraceId = bytes.Repeat([]byte{9}, 16) }),
		"long string": named(func(s *tracepb.Span) { s.TraceState = sbxLongString(16385) + m }),
		"too many":    named(func(s *tracepb.Span) { s.Attributes = append(sbxAttrs(129), sbxStr(m, m)) }),
		"strindex":    named(func(s *tracepb.Span) { s.Attributes = []*commonpb.KeyValue{{Key: m, KeyStrindex: 1}} }),
		"bytes": named(func(s *tracepb.Span) {
			s.Attributes = []*commonpb.KeyValue{{Key: m, Value: &commonpb.AnyValue{Value: &commonpb.AnyValue_BytesValue{BytesValue: []byte(m)}}}}
		}),
		"too deep": named(func(s *tracepb.Span) { s.Attributes = []*commonpb.KeyValue{{Key: m, Value: sbxNested(5)}} }),
		"reserved": func() *tracepb.TracesData {
			td := named(func(*tracepb.Span) {})
			td.ResourceSpans[0].Resource.Attributes = []*commonpb.KeyValue{sbxStr("service.name", "wardyn"+m)}
			return td
		}(),
		"zero spans":   func() *tracepb.TracesData { td := sbxExport(); td.ResourceSpans[0].SchemaUrl = m; return td }(),
		"hold secret":  named(func(*tracepb.Span) {}),
		"not whole":    named(func(*tracepb.Span) {}),
		"nil masker":   named(func(*tracepb.Span) {}),
		"plain secret": named(func(*tracepb.Span) {}),
	}
	for name, td := range cases {
		t.Run(name, func(t *testing.T) {
			mask := sbxMask()
			switch name {
			case "hold secret", "plain secret":
				mask = sbxMask(m)
			case "not whole":
				mask = func(_ uuid.UUID, b []byte) ([]byte, bool) { return b, false }
			case "nil masker":
				mask = nil
			}
			_, err := sbxCheck(t, td, mask)
			if err == nil {
				t.Fatal("want a refusal")
			}
			if strings.Contains(err.Error(), m) {
				t.Errorf("error %q holds planted content", err)
			}
		})
	}
}

// sbxSeen is a masker that keeps the last buffer it was given and masks nothing.
func sbxSeen(seen *[]byte, calls *int) sinks.RunValueMasker {
	return func(_ uuid.UUID, b []byte) ([]byte, bool) {
		*seen, *calls = slices.Clone(b), *calls+1
		return b, true
	}
}

func sbxAnyOf(v *commonpb.AnyValue_StringValue) *commonpb.AnyValue {
	return &commonpb.AnyValue{Value: v}
}

// TestCheckSandboxSpans_ExplicitDefaultsAreScanned: an AnyValue that selects an empty string, integer 0, double 0 or
// double -0 keeps that selection in the re-encoding, so its text and delimiter are in the scanned buffer; an
// AnyValue that selects nothing adds only its key.
func TestCheckSandboxSpans_ExplicitDefaultsAreScanned(t *testing.T) {
	sel := func(v *commonpb.AnyValue) []byte {
		sp := sbxSpan()
		sp.Name = ""
		sp.Attributes = []*commonpb.KeyValue{{Key: "k", Value: v}}
		var seen []byte
		var calls int
		if _, err := sbxCheck(t, sbxExport(sp), sbxSeen(&seen, &calls)); err != nil || calls != 1 {
			t.Fatalf("err = %v, masker calls = %d", err, calls)
		}
		i := bytes.Index(seen, []byte("k\x00"))
		if i < 0 {
			t.Fatalf("the key is not in the buffer %q", seen)
		}
		return seen[i:]
	}
	for name, tc := range map[string]struct {
		v    *commonpb.AnyValue
		want string
	}{
		"absent":       {&commonpb.AnyValue{}, "k\x00"},
		"empty string": {sbxAnyOf(&commonpb.AnyValue_StringValue{}), "k\x00\x00"},
		"int zero":     {&commonpb.AnyValue{Value: &commonpb.AnyValue_IntValue{}}, "k\x000\x00"},
		"double zero":  {&commonpb.AnyValue{Value: &commonpb.AnyValue_DoubleValue{}}, "k\x000\x00"},
		"double -0":    {&commonpb.AnyValue{Value: &commonpb.AnyValue_DoubleValue{DoubleValue: math.Copysign(0, -1)}}, "k\x00-0\x00"},
		"int nonzero":  {&commonpb.AnyValue{Value: &commonpb.AnyValue_IntValue{IntValue: -5}}, "k\x00-5\x00"},
	} {
		t.Run(name, func(t *testing.T) {
			if got := sel(tc.v); !bytes.HasPrefix(got, []byte(tc.want)) || (name == "absent" && len(got) != len(tc.want)) {
				t.Fatalf("buffer from the key = %q, want %q", got, tc.want)
			}
		})
	}
}

// TestCheckSandboxSpans_ScanBufferBounded: the expanded secret-check buffer is refused as scan_too_large, before the
// masker is called, once it passes its bound; a buffer exactly at the bound passes.
func TestCheckSandboxSpans_ScanBufferBounded(t *testing.T) {
	export := func() *tracepb.TracesData {
		sp := sbxSpan()
		sp.Attributes = []*commonpb.KeyValue{sbxStr("k", strings.Repeat("v", 100))}
		return sbxExport(sp)
	}
	var seen []byte
	var calls int
	if _, err := sbxCheck(t, export(), sbxSeen(&seen, &calls)); err != nil {
		t.Fatal(err)
	}
	size := len(seen)
	for name, tc := range map[string]struct {
		limit int
		ok    bool
	}{"at the bound": {size, true}, "one past": {size - 1, false}} {
		t.Run(name, func(t *testing.T) {
			defer sinks.SetSecretBufLimit(tc.limit)()
			calls = 0
			out, err := sbxCheck(t, export(), sbxSeen(&seen, &calls))
			if tc.ok {
				if err != nil || calls != 1 {
					t.Fatalf("err = %v, masker calls = %d, want a pass", err, calls)
				}
				return
			}
			sbxWantLabel(t, out, err, "scan_too_large")
			if calls != 0 {
				t.Fatalf("the masker was called %d times on a refused buffer", calls)
			}
		})
	}
	t.Run("doubles expand past the wire", func(t *testing.T) {
		defer sinks.SetSecretBufLimit(4096)()
		var vals []*commonpb.AnyValue
		for range 100 { // 9 bytes each on the wire, about 300 characters each as text
			vals = append(vals, &commonpb.AnyValue{Value: &commonpb.AnyValue_DoubleValue{DoubleValue: 1e300}})
		}
		sp := sbxSpan()
		sp.Attributes = []*commonpb.KeyValue{{Key: "k", Value: &commonpb.AnyValue{Value: &commonpb.AnyValue_ArrayValue{ArrayValue: &commonpb.ArrayValue{Values: vals}}}}}
		calls = 0
		out, err := sbxCheck(t, sbxExport(sp), sbxSeen(&seen, &calls))
		sbxWantLabel(t, out, err, "scan_too_large")
		if calls != 0 {
			t.Fatalf("the masker was called %d times", calls)
		}
	})
}
