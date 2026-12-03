// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package sinks_test

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/audit/sinks"
	"github.com/cjohnstoniv/wardyn/internal/tracectx"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// TestOTLPTraces_LookupFailureNeverUsesCallerTrace: when the run's trace id cannot be read, the run's rows keep
// their log records but carry no trace or span id and get no span, whatever the correlation id holds. A confirmed
// untraced run still follows its correlation id.
func TestOTLPTraces_LookupFailureNeverUsesCallerTrace(t *testing.T) {
	rows := func() []exportedRow {
		return []exportedRow{
			{"run.trace.start", map[string]any{}},
			{"egress.allow", map[string]any{"host": "example.com", "span_id": callSpanID}},
			{"run.exec", map[string]any{}},
		}
	}
	send := func(lookup sinks.RunTraceLookup) exported {
		pre := func(f *sinks.Fanout) {
			f.EnrichRuns(lookupCorr(validTP), nil, nil)
			f.EnrichTraces(lookup)
		}
		var evs []types.AuditEvent
		for _, r := range rows() {
			evs = append(evs, traceEv(r.action, "success", r.data))
		}
		return exportRows(t, pre, evs...)
	}

	down := send(lookupOf("", false, errors.New("store down")))
	if len(down.spans) != 0 {
		t.Errorf("%d spans exported for rows whose trace id could not be read: %s", len(down.spans), down.rawSpans)
	}
	if len(down.logs) != 3 {
		t.Fatalf("%d log records, want all 3 kept", len(down.logs))
	}
	for _, rec := range down.logs {
		if rec["traceId"] != nil || rec["spanId"] != nil {
			t.Errorf("log record has ids %v/%v on a failed lookup", rec["traceId"], rec["spanId"])
		}
		if strOf(rec, "wardyn.correlation_id") != validTP {
			t.Errorf("the log record lost its correlation id: %v", rec["attributes"])
		}
	}
	if strings.Contains(down.rawSpans, tpTraceID) {
		t.Errorf("the caller's trace id reached a span: %s", down.rawSpans)
	}

	// A caller's own trace_unavailable key is not trusted: it is removed, and a traced run's row is traced.
	pre := func(f *sinks.Fanout) { traced(f) }
	forged := exportRows(t, pre, traceEv("run.exec", "success", map[string]any{"trace_unavailable": true}))
	if len(forged.spans) != 1 || forged.spans[0]["traceId"] != minted {
		t.Errorf("a forged trace_unavailable changed a traced row: %s", forged.rawSpans)
	}

	// Confirmed untraced: the compatibility derivation from the correlation id stays.
	plain := send(lookupOf("", true, nil))
	if len(plain.spans) != 3 || plain.spans[0]["traceId"] != tpTraceID {
		t.Errorf("an untraced run's spans = %s, want the correlation id's trace", plain.rawSpans)
	}
}

type exportedRow struct {
	action string
	data   map[string]any
}

// TestOTLPTraces_MalformedDataAgreesOnBothPaths: data that is not exactly one JSON object supplies no id to the
// encoder, as the scrub refuses to read it: a valid-looking trace_id in front of trailing input is not an id,
// whether the row came through the fan-out or straight to the sink.
func TestOTLPTraces_MalformedDataAgreesOnBothPaths(t *testing.T) {
	runHex := strings.ReplaceAll(traceRun.String(), "-", "")
	for name, data := range map[string]string{
		"trailing text":   `{"trace_id":"` + tpTraceID + `"}x`,
		"second object":   `{"trace_id":"` + tpTraceID + `","span_id":"` + callSpanID + `"} {"a":1}`,
		"trailing commas": `{"trace_id":"` + tpTraceID + `"},`,
	} {
		for _, via := range []string{"fanout", "direct"} {
			t.Run(name+" "+via, func(t *testing.T) {
				var pre func(*sinks.Fanout)
				if via == "fanout" {
					pre = traced
				}
				ev := traceEv("egress.allow", "success", nil)
				ev.Data = []byte(data)
				x := exportRows(t, pre, ev)
				if len(x.spans) != 1 {
					t.Fatalf("%d spans", len(x.spans))
				}
				// Through the fan-out the run's own id places the row; straight to the sink nothing does, and the
				// run id's bytes are the fallback. Never the trace id the payload spells.
				want := runHex
				if via == "fanout" {
					want = minted
				}
				if got := x.spans[0]["traceId"]; got == tpTraceID || got != want {
					t.Errorf("trace id %v from malformed data; want %s", got, want)
				}
				var wantParent any // the run span for a traced row, none for an untraced one
				if via == "fanout" {
					wantParent = tracectx.RunSpanID(minted, traceRun)
				}
				if x.spans[0]["parentSpanId"] != wantParent {
					t.Errorf("parent %v from malformed data, want %v", x.spans[0]["parentSpanId"], wantParent)
				}
			})
		}
	}
	// The scrub leaves the same payload alone, so the sink sees what the encoder refuses.
	sink := &lastSink{}
	f := sinks.NewFanout(sink)
	f.EnrichTraces(lookupOf(minted, true, nil))
	run := uuid.New()
	ev := runEvent(&run, `{"trace_id":"`+tpTraceID+`"}x`)
	if err := f.Emit(context.Background(), ev); err != nil || string(sink.ev.Data) != string(ev.Data) {
		t.Errorf("scrub changed a malformed payload: %v %s", err, sink.ev.Data)
	}
	// The well-formed twin is read.
	ok := traceEv("egress.allow", "success", map[string]any{"trace_id": tpTraceID})
	if x := exportRows(t, nil, ok); x.spans[0]["traceId"] != tpTraceID {
		t.Errorf("a well-formed trace_id was not read: %s", x.rawSpans)
	}
}

func callRow(usage map[string]any, start, end string) map[string]any {
	return map[string]any{
		"trace_id": minted, "span_id": callSpanID, "context": "run", "started_at": start, "sent_at": start, "ended_at": end,
		"ending": "complete", "status": 200, "request_model": "model-a", "usage": usage, "method": "POST", "evidence_source": "wardyn",
	}
}

const maxInt = int64(9223372036854775807)

// TestOTLPTraces_GenAIInputSumOverflow: the computed input is the exact maximum or it is not reported; the other
// counts stay.
func TestOTLPTraces_GenAIInputSumOverflow(t *testing.T) {
	usage := func(in, cr int64) map[string]any {
		return map[string]any{"vendor": "anthropic", "model": "model-a", "state": "counted", "input_tokens": in, "output_tokens": 3,
			"cache_read_tokens": cr, "cache_write_tokens": 0, "reasoning_tokens": 0}
	}
	exact := exportRows(t, nil, traceEv("egress.call.end", "success", callRow(usage(maxInt-1, 1), "2026-12-01T12:00:00Z", "2026-12-01T12:00:01Z")))
	sp := spanNamed(t, exact, "chat model-a")
	if intOf(sp, "gen_ai.usage.input_tokens") != "9223372036854775807" {
		t.Errorf("exact maximum input = %q", intOf(sp, "gen_ai.usage.input_tokens"))
	}
	over := exportRows(t, nil, traceEv("egress.call.end", "success", callRow(usage(maxInt, 1), "2026-12-01T12:00:00Z", "2026-12-01T12:00:01Z")))
	sp = spanNamed(t, over, "chat model-a")
	if attrVal(sp, "gen_ai.usage.input_tokens") != nil {
		t.Errorf("an overflowing input sum was reported: %v", attrVal(sp, "gen_ai.usage.input_tokens"))
	}
	if intOf(sp, "gen_ai.usage.output_tokens") != "3" || intOf(sp, "gen_ai.usage.cache_read.input_tokens") != "1" {
		t.Errorf("the other counts were lost: %v", sp["attributes"])
	}
}

// TestOTLPTraces_CallTimesAtTheEpoch: a call starting exactly at the epoch is a call span with start "0"; one
// starting before it is not representable and gets the row's plain span.
func TestOTLPTraces_CallTimesAtTheEpoch(t *testing.T) {
	x := exportRows(t, nil, traceEv("egress.call.end", "success", callRow(nil, "1970-01-01T00:00:00Z", "1970-01-01T00:00:01Z")))
	sp := spanNamed(t, x, "POST")
	if sp["startTimeUnixNano"] != "0" || sp["endTimeUnixNano"] != "1000000000" || sp["kind"] != float64(3) {
		t.Errorf("epoch call span = %v", sp)
	}
	for name, start := range map[string]string{"one second before": "1969-12-31T23:59:59Z", "far before": "1600-01-01T00:00:00Z", "after the int64 range": "2300-01-01T00:00:00Z"} {
		end := "1970-01-01T00:00:01Z"
		if name == "after the int64 range" {
			end = "2300-01-01T00:00:01Z"
		}
		x := exportRows(t, nil, traceEv("egress.call.end", "success", callRow(nil, start, end)))
		if len(x.spans) != 1 || x.spans[0]["name"] != "egress.call.end" {
			t.Errorf("%s: spans = %s, want the plain span", name, x.rawSpans)
		}
		if strings.Contains(x.rawSpans, `"-`) {
			t.Errorf("%s: a negative time was exported: %s", name, x.rawSpans)
		}
	}
}

// TestOTLPTraces_LookupFailureWithDataThatTakesNoKey: a failed lookup gives no ids and no span even when the row's
// data is a JSON array, a scalar or malformed, which cannot carry a marker key; the log record is kept, and the
// stored data and every other child sink's copy are unchanged.
func TestOTLPTraces_LookupFailureWithDataThatTakesNoKey(t *testing.T) {
	down := errors.New("store down")
	for name, data := range map[string]string{
		"array":     `[{"correlation_id":"` + validTP + `"}]`,
		"scalar":    `"` + validTP + `"`,
		"malformed": `{"correlation_id":"` + validTP + `"`,
		"trailing":  `{"correlation_id":"` + validTP + `"}x`,
		"null":      `null`,
		"empty":     ``,
		"object":    `{"correlation_id":"` + validTP + `"}`,
	} {
		t.Run(name, func(t *testing.T) {
			ev := traceEv("egress.allow", "success", nil)
			ev.Data = []byte(data)
			x := exportRows(t, func(f *sinks.Fanout) { f.EnrichTraces(lookupOf("", false, down)) }, ev)
			if len(x.spans) != 0 {
				t.Errorf("spans for a row whose trace id could not be read: %s", x.rawSpans)
			}
			if len(x.logs) != 1 {
				t.Fatalf("%d log records, want the row kept", len(x.logs))
			}
			if x.logs[0]["traceId"] != nil || x.logs[0]["spanId"] != nil {
				t.Errorf("log record ids %v/%v", x.logs[0]["traceId"], x.logs[0]["spanId"])
			}
			other := &lastSink{}
			f := sinks.NewFanout(other)
			f.EnrichTraces(lookupOf("", false, down))
			run := traceRun
			stored := runEvent(&run, data)
			if err := f.Emit(context.Background(), stored); err != nil || string(other.ev.Data) != data {
				t.Errorf("another sink's data = %q (%v), want the original %q", other.ev.Data, err, data)
			}
		})
	}
}

// TestOTLPTraces_KnownTraceWithDataThatTakesNoKey: a run whose minted trace id was read keeps every row in that
// trace when the row's data is a scalar, an array or malformed (the id travels in the context, not the data), and
// the other sinks' copies stay as they were.
func TestOTLPTraces_KnownTraceWithDataThatTakesNoKey(t *testing.T) {
	for name, data := range map[string]string{
		"scalar":    `"` + validTP + `"`,
		"array":     `[1,2]`,
		"malformed": `{"correlation_id":`,
		"trailing":  `{"a":1}x`,
	} {
		t.Run(name, func(t *testing.T) {
			ev := traceEv("egress.allow", "success", nil)
			ev.Data = []byte(data)
			x := exportRows(t, traced, ev)
			if len(x.spans) != 1 || x.spans[0]["traceId"] != minted {
				t.Fatalf("spans = %s, want one in the minted trace %s", x.rawSpans, minted)
			}
			if len(x.logs) != 1 || x.logs[0]["traceId"] != minted || x.logs[0]["spanId"] != x.spans[0]["spanId"] {
				t.Errorf("the log record is not in the span's trace: %v", x.logs)
			}
			other := &lastSink{}
			f := sinks.NewFanout(other)
			f.EnrichTraces(lookupOf(minted, true, nil))
			run := traceRun
			if err := f.Emit(context.Background(), runEvent(&run, data)); err != nil || string(other.ev.Data) != data {
				t.Errorf("another sink's data = %q (%v), want the original %q", other.ev.Data, err, data)
			}
		})
	}
}

// exportRedacted sends one row through a fan-out over an otlp sink built from config (redact rules included) and
// returns what the collector got.
func exportRedacted(t *testing.T, redact string, lookup sinks.RunTraceLookup, ev types.AuditEvent, requests int) exported {
	t.Helper()
	rcv := newOTLPReceiver(t, nil)
	cfg := `{"redact_key":{"id":"k1","secret":"test-value-not-a-secret-0123456789"},"otlp":{"endpoint":"` + rcv.srv.URL +
		`","batch_size":1,"flush_interval":"20ms","traces":true,"redact":` + redact + `}}`
	built, err := sinks.ParseSinks([]byte(cfg))
	if err != nil || len(built) != 1 {
		t.Fatalf("ParseSinks: %v (%d sinks)", err, len(built))
	}
	sink := built[0].(*sinks.OTLPSink)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { sink.Run(ctx); close(done) }()
	f := sinks.NewFanout(sink)
	f.EnrichRuns(lookupCorr(validTP), nil, nil)
	f.EnrichTraces(lookup)
	if err := f.Emit(context.Background(), ev); err != nil {
		t.Fatal(err)
	}
	waitThenSettle(t, 60*time.Millisecond, func() bool { return rcv.count() >= requests })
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

// TestOTLPTraces_RedactionNeverMovesTheTrace: whatever the sink's drop and hash rules do to data.trace_id,
// data.trace_unavailable, the correlation id or the whole payload, a row of a run whose id was read stays in the
// minted trace, and a row of a run whose id could not be read has no trace or span id, never the caller's trace.
func TestOTLPTraces_RedactionNeverMovesTheTrace(t *testing.T) {
	rules := map[string]string{
		"drop trace_id":              `{"drop":["data.trace_id"]}`,
		"hash trace_id":              `{"hash":["data.trace_id"]}`,
		"drop trace_unavailable":     `{"drop":["data.trace_unavailable"]}`,
		"hash trace_unavailable":     `{"hash":["data.trace_unavailable"]}`,
		"drop both and correlation":  `{"drop":["data.trace_id","data.trace_unavailable","data.correlation_id"]}`,
		"hash both and correlation":  `{"hash":["data.trace_id","data.trace_unavailable","data.correlation_id"]}`,
		"drop the call span id":      `{"drop":["data.span_id"]}`,
		"hash the trace id and path": `{"hash":["data.trace_id","path"]}`,
	}
	datas := map[string]string{
		"object": `{"host":"example.com","path":"/x"}`,
		"scalar": `"` + validTP + `"`,
		"array":  `[{"trace_id":"` + tpTraceID + `"}]`,
	}
	for rname, rule := range rules {
		for dname, data := range datas {
			mk := func() types.AuditEvent {
				ev := traceEv("egress.allow", "success", nil)
				ev.Data = []byte(data)
				return ev
			}
			t.Run(rname+" "+dname+" known", func(t *testing.T) {
				x := exportRedacted(t, rule, lookupOf(minted, true, nil), mk(), 2)
				if len(x.spans) != 1 || x.spans[0]["traceId"] != minted {
					t.Fatalf("spans = %s, want one in %s", x.rawSpans, minted)
				}
				if len(x.logs) != 1 || x.logs[0]["traceId"] != minted {
					t.Errorf("log = %v, want trace %s", x.logs, minted)
				}
			})
			t.Run(rname+" "+dname+" unavailable", func(t *testing.T) {
				x := exportRedacted(t, rule, lookupOf("", false, errors.New("store down")), mk(), 1)
				if len(x.spans) != 0 {
					t.Errorf("spans for an unreadable trace id: %s", x.rawSpans)
				}
				if len(x.logs) != 1 || x.logs[0]["traceId"] != nil || x.logs[0]["spanId"] != nil {
					t.Errorf("log = %v, want the record with no ids", x.logs)
				}
				if strings.Contains(x.rawSpans+x.rawLogs, `"traceId":"`+tpTraceID) {
					t.Errorf("the caller's trace id was used: %s %s", x.rawSpans, x.rawLogs)
				}
			})
		}
	}
}
