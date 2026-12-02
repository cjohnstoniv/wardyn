// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/google/uuid"
	collectorpb "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	commonpb "go.opentelemetry.io/proto/otlp/common/v1"
	resourcepb "go.opentelemetry.io/proto/otlp/resource/v1"
	tracepb "go.opentelemetry.io/proto/otlp/trace/v1"
	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"

	"github.com/cjohnstoniv/wardyn/internal/api"
	"github.com/cjohnstoniv/wardyn/internal/audit/sinks"
	"github.com/cjohnstoniv/wardyn/internal/secretmask"
)

const (
	relayTestTrace  = "0af7651916cd43dd8448eb211c80319c"
	relayTestSecret = "FAKE-registered-value-0001"
)

// fakeCollector records the bodies posted to /v1/traces and answers with answer.
type fakeCollector struct {
	mu     sync.Mutex
	bodies [][]byte
	answer []byte
	srv    *httptest.Server
}

func newFakeCollector(t *testing.T, answer []byte) *fakeCollector {
	t.Helper()
	c := &fakeCollector{answer: answer}
	c.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		c.mu.Lock()
		c.bodies = append(c.bodies, b)
		c.mu.Unlock()
		w.Header().Set("Content-Type", "application/x-protobuf")
		_, _ = w.Write(c.answer)
	}))
	t.Cleanup(c.srv.Close)
	return c
}

func (c *fakeCollector) received() [][]byte {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([][]byte(nil), c.bodies...)
}

func relayFor(t *testing.T, c *fakeCollector, reg *secretmask.Registry, covered bool) (api.OTLPTraceRelay, *sinks.Fanout) {
	t.Helper()
	sink, err := sinks.NewOTLPSink(sinks.OTLPConfig{Endpoint: c.srv.URL, Traces: true, SandboxTraces: true, Timeout: "2s"})
	if err != nil {
		t.Fatal(err)
	}
	fan := sinks.NewFanout(sink)
	return newOTLPTraceRelay(fan, runValueMasker(reg, func(uuid.UUID) bool { return covered })), fan
}

func relaySpan(attrs ...*commonpb.KeyValue) *tracepb.Span {
	id, _ := hex.DecodeString(relayTestTrace)
	return &tracepb.Span{TraceId: id, SpanId: []byte{1, 2, 3, 4, 5, 6, 7, 8}, Name: "work", Attributes: attrs}
}

func relayExport(t *testing.T, resourceAttrs []*commonpb.KeyValue, spans ...*tracepb.Span) []byte {
	t.Helper()
	b, err := proto.Marshal(&tracepb.TracesData{ResourceSpans: []*tracepb.ResourceSpans{{
		Resource:   &resourcepb.Resource{Attributes: resourceAttrs},
		ScopeSpans: []*tracepb.ScopeSpans{{Spans: spans}},
	}}})
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func strKV(k, v string) *commonpb.KeyValue {
	return &commonpb.KeyValue{Key: k, Value: &commonpb.AnyValue{Value: &commonpb.AnyValue_StringValue{StringValue: v}}}
}

func kvlistKV(k string, inner ...*commonpb.KeyValue) *commonpb.KeyValue {
	return &commonpb.KeyValue{Key: k, Value: &commonpb.AnyValue{Value: &commonpb.AnyValue_KvlistValue{KvlistValue: &commonpb.KeyValueList{Values: inner}}}}
}

func registryWith(runID uuid.UUID) *secretmask.Registry {
	reg := secretmask.NewRegistry()
	_ = reg.Add(runID, []byte(relayTestSecret))
	return reg
}

func TestOTLPTraceRelay_RealRegistry(t *testing.T) {
	runID, other := uuid.New(), uuid.New()
	c := newFakeCollector(t, nil)
	relay, _ := relayFor(t, c, registryWith(runID), true)

	// A secret in a nested kvlist value is refused and the collector gets nothing.
	held := relayExport(t, nil, relaySpan(kvlistKV("outer", strKV("inner", relayTestSecret))))
	if _, _, err := relay.RelayTraces(context.Background(), runID, relayTestTrace, held); !errors.Is(err, api.ErrOTLPHoldsSecret) {
		t.Fatalf("err = %v, want ErrOTLPHoldsSecret", err)
	}
	if got := c.received(); len(got) != 0 {
		t.Fatalf("the collector got %d exports, want none", len(got))
	}

	// An export without it is relayed, stamped with the run although it named another.
	clean := relayExport(t, []*commonpb.KeyValue{strKV("wardyn.run_id", other.String())}, relaySpan(strKV("k", "v")))
	answer, note, err := relay.RelayTraces(context.Background(), runID, relayTestTrace, clean)
	if err != nil || note != "" || len(answer) != 0 {
		t.Fatalf("answer %x note %q err %v, want an empty accepted answer", answer, note, err)
	}
	got := c.received()
	if len(got) != 1 {
		t.Fatalf("the collector got %d exports, want 1", len(got))
	}
	var td tracepb.TracesData
	if err := proto.Unmarshal(got[0], &td); err != nil {
		t.Fatal(err)
	}
	var runIDs []string
	for _, kv := range td.ResourceSpans[0].Resource.Attributes {
		if kv.Key == "wardyn.run_id" {
			runIDs = append(runIDs, kv.Value.GetStringValue())
		}
	}
	if len(runIDs) != 1 || runIDs[0] != runID.String() {
		t.Fatalf("wardyn.run_id = %v, want exactly the run %s", runIDs, runID)
	}

	// A span in another trace is refused; coverage that is not whole is unchecked.
	foreign := relaySpan()
	foreign.TraceId = bytes.Repeat([]byte{9}, 16)
	if _, _, err := relay.RelayTraces(context.Background(), runID, relayTestTrace, relayExport(t, nil, foreign)); !errors.Is(err, api.ErrOTLPOtherTrace) {
		t.Fatalf("err = %v, want ErrOTLPOtherTrace", err)
	}
	if _, _, err := relay.RelayTraces(context.Background(), runID, relayTestTrace, []byte("not protobuf \xff")); !errors.Is(err, api.ErrOTLPInvalid) {
		t.Fatalf("err = %v, want ErrOTLPInvalid", err)
	}
	unchecked, _ := relayFor(t, newFakeCollector(t, nil), registryWith(runID), false)
	if _, _, err := unchecked.RelayTraces(context.Background(), runID, relayTestTrace, clean); !errors.Is(err, api.ErrOTLPUnchecked) {
		t.Fatalf("err = %v, want ErrOTLPUnchecked", err)
	}
}

func TestOTLPTraceRelay_RefusesTheSinkServiceName(t *testing.T) {
	runID := uuid.New()
	c := newFakeCollector(t, nil)
	sink, err := sinks.NewOTLPSink(sinks.OTLPConfig{Endpoint: c.srv.URL, Traces: true, SandboxTraces: true, Timeout: "2s", ServiceName: "agents-prod"})
	if err != nil {
		t.Fatal(err)
	}
	relay := newOTLPTraceRelay(sinks.NewFanout(sink), runValueMasker(registryWith(runID), func(uuid.UUID) bool { return true }))
	export := relayExport(t, []*commonpb.KeyValue{strKV("service.name", "Agents-Prod")}, relaySpan())
	_, _, err = relay.RelayTraces(context.Background(), runID, relayTestTrace, export)
	if !errors.Is(err, api.ErrOTLPInvalid) || !strings.HasSuffix(err.Error(), ": reserved_name") {
		t.Fatalf("err = %v, want ErrOTLPInvalid with reserved_name", err)
	}
	if got := c.received(); len(got) != 0 {
		t.Fatalf("the collector got %d exports, want none", len(got))
	}
}

func TestOTLPTraceRelay_UnknownFieldNeverReachesCollector(t *testing.T) {
	runID := uuid.New()
	c := newFakeCollector(t, nil)
	relay, _ := relayFor(t, c, registryWith(runID), true)
	const marker = "UNKNOWNMARKER"
	withMarker := func(b []byte) []byte {
		return protowire.AppendString(protowire.AppendTag(b, 999, protowire.BytesType), marker)
	}
	// Field 999 inside a span attribute's value, then at the top level.
	span := relaySpan(strKV("k", "v"))
	body := relayExport(t, nil, span)
	var td tracepb.TracesData
	if err := proto.Unmarshal(body, &td); err != nil {
		t.Fatal(err)
	}
	value := td.ResourceSpans[0].ScopeSpans[0].Spans[0].Attributes[0].Value
	value.ProtoReflect().SetUnknown(withMarker(nil))
	body, err := proto.Marshal(&td)
	if err != nil {
		t.Fatal(err)
	}
	body = withMarker(body)
	if _, _, err := relay.RelayTraces(context.Background(), runID, relayTestTrace, body); err != nil {
		t.Fatalf("relay: %v", err)
	}
	got := c.received()
	if len(got) != 1 || bytes.Contains(got[0], []byte(marker)) {
		t.Fatalf("collector got %d exports; the marker reached it: %v", len(got), len(got) == 1 && bytes.Contains(got[0], []byte(marker)))
	}
}

func TestOTLPTraceRelay_PartialAnswer(t *testing.T) {
	runID := uuid.New()
	export := relayExport(t, nil, relaySpan(), relaySpan(), relaySpan())
	for _, tc := range []struct {
		name     string
		rejected int64
		note     string
	}{{"partial", 2, "partial"}, {"warning", 0, "warning"}} {
		t.Run(tc.name, func(t *testing.T) {
			collectorAnswer, err := proto.Marshal(&collectorpb.ExportTraceServiceResponse{PartialSuccess: &collectorpb.ExportTracePartialSuccess{
				RejectedSpans: tc.rejected, ErrorMessage: "COLLECTORTEXT"}})
			if err != nil {
				t.Fatal(err)
			}
			c := newFakeCollector(t, collectorAnswer)
			relay, _ := relayFor(t, c, registryWith(runID), true)
			answer, note, err := relay.RelayTraces(context.Background(), runID, relayTestTrace, export)
			if err != nil || note != tc.note {
				t.Fatalf("note %q err %v, want note %q", note, err, tc.note)
			}
			if bytes.Contains(answer, []byte("COLLECTORTEXT")) {
				t.Fatalf("the collector's text reached the answer: %q", answer)
			}
			var msg collectorpb.ExportTraceServiceResponse
			if err := proto.Unmarshal(answer, &msg); err != nil {
				t.Fatalf("answer: %v", err)
			}
			ps := msg.GetPartialSuccess()
			if ps.GetRejectedSpans() != tc.rejected || len(ps.GetErrorMessage()) < len("wardyn: ") || ps.GetErrorMessage()[:8] != "wardyn: " {
				t.Fatalf("partial success = %v, want %d rejected and Wardyn's own text", ps, tc.rejected)
			}
		})
	}
}

func TestOTLPTraceRelay_NotBuiltWithoutSandboxTraces(t *testing.T) {
	sink, err := sinks.NewOTLPSink(sinks.OTLPConfig{Endpoint: "http://collector.example", Traces: true})
	if err != nil {
		t.Fatal(err)
	}
	for _, fan := range []*sinks.Fanout{sinks.NewFanout(sink), sinks.NewFanout(), nil} {
		if relay := newOTLPTraceRelay(fan, nil); relay != nil {
			t.Fatalf("relay = %#v, want a nil interface (not a typed nil)", relay)
		}
	}
}
