// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package sinks

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/url"
	"strconv"
	"strings"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/egress"
	"github.com/cjohnstoniv/wardyn/internal/tracectx"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// otlpTracesPath is the OTLP/HTTP path spans go to; it sits beside the logs path.
const otlpTracesPath = "/v1/traces"

// signalTarget is the collector URL another signal is POSTed to: the logs target
// with its final /v1/logs swapped for path (otlpTracesPath, otlpMetricsPath), so
// the endpoint's query and any path prefix carry over.
func signalTarget(logsTarget, path string) string {
	u, err := url.Parse(logsTarget)
	if err != nil {
		return logsTarget
	}
	setEscapedPath(u, strings.TrimSuffix(u.EscapedPath(), otlpLogsPath)+path)
	return u.String()
}

// setEscapedPath sets u's path from its escaped form, so an encoded slash in a
// path prefix stays encoded: Path and RawPath are set together.
func setEscapedPath(u *url.URL, escaped string) {
	path, err := url.PathUnescape(escaped)
	if err != nil {
		return
	}
	u.Path, u.RawPath = path, escaped
}

// traceparent is a parsed W3C traceparent.
type traceparent struct {
	traceID  [16]byte
	parentID [8]byte
}

// parseTraceparent reads a W3C traceparent, "00-<32 hex>-<16 hex>-<2 hex>", and
// accepts nothing looser: tracectx.Strict's rule.
func parseTraceparent(s string) (traceparent, bool) {
	var tp traceparent
	trace, parent, ok := tracectx.Strict(s)
	if !ok {
		return tp, false
	}
	// Strict checked lengths and the alphabet, so neither decode can fail.
	_, _ = hex.Decode(tp.traceID[:], []byte(trace))
	_, _ = hex.Decode(tp.parentID[:], []byte(parent))
	return tp, true
}

// traceIDs are the ids a run-scoped row carries on its log record and its span.
type traceIDs struct {
	trace  string // 32 lowercase hex
	span   string // 16 lowercase hex
	parent string // 16 lowercase hex, or "" when the row has no parent span

	// linkTrace and linkSpan are the caller's ids a traced run's root span links to; "" for every other row.
	linkTrace, linkSpan string
}

// hasTrace reports whether a row has a trace: it is run-scoped.
func hasTrace(ev types.AuditEvent) bool { return ev.RunID != nil && *ev.RunID != uuid.Nil }

// tracedRow reads the data of a row of a traced run: one whose data holds a valid trace_id, which the fan-out
// stamped from the run's minted id after it removed any the caller's data held. nil for every other row.
func tracedRow(ev types.AuditEvent) spanRow {
	if !hasTrace(ev) || !bytes.Contains(ev.Data, []byte(`"`+TraceIDKey+`"`)) {
		return nil
	}
	row := readSpanRow(ev.Data)
	if row == nil || !tracectx.ValidTraceID(row.str(TraceIDKey)) {
		return nil
	}
	return row
}

// traceUnavailable reports whether the fan-out could not read the row's run's trace id (TraceUnavailableKey). Such
// a row has no trace ids at all: only the minted id may place a traced run's row, and the caller's correlation id
// is never a fallback for it. Its log record is kept, without trace or span id, and it has no span.
func traceUnavailable(ev types.AuditEvent) bool {
	if !hasTrace(ev) || !bytes.Contains(ev.Data, []byte(`"`+TraceUnavailableKey+`"`)) {
		return false
	}
	row := readSpanRow(ev.Data)
	return row != nil && row[TraceUnavailableKey] == true
}

// idsFor derives a row's ids from the row alone, so a retry and both deliveries
// (logs and spans) agree. ok is false for a row with no run, which has no trace.
func idsFor(ev types.AuditEvent) (traceIDs, bool) {
	return idsOf(ev, tracedRow(ev))
}

// hasSpan reports whether the encoder gives ev a span: the test delivery applies (idsFor), so the loss count of a
// shed row agrees with what its delivery would have sent. A row whose run's trace id could not be read has a log
// record and no span.
func hasSpan(ev types.AuditEvent) bool {
	_, ok := idsFor(ev)
	return ok
}

// idsOf is idsFor for a row whose traced data (nil when untraced) is already read.
//
// An untraced row's trace id is the correlation id's traceparent when it is a valid one, else
// the first 16 bytes of SHA-256(correlation id), else the run id's 16 bytes. The
// span id is the first 8 bytes of SHA-256(event id); a row with no event id hashes
// its run id, action and time instead, so rows do not all share one span id.
//
// A traced row's trace id is the run's minted id, never the caller's. The run's own span is the run span; a call
// record's span is the proxy's id; and a decision that names its call is that call's child.
func idsOf(ev types.AuditEvent, row spanRow) (traceIDs, bool) {
	if !hasTrace(ev) {
		return traceIDs{}, false
	}
	var ids traceIDs
	if row == nil {
		if traceUnavailable(ev) {
			return traceIDs{}, false
		}
		corr := correlationID(ev.Data)
		var tid [16]byte
		if tp, ok := parseTraceparent(corr); ok {
			tid = tp.traceID
			ids.parent = hex.EncodeToString(tp.parentID[:])
		} else if corr != "" {
			sum := sha256.Sum256([]byte(corr))
			copy(tid[:], sum[:16])
		}
		if tid == ([16]byte{}) {
			tid = [16]byte(*ev.RunID)
		}
		ids.trace = hex.EncodeToString(tid[:])
		ids.span = eventSpanID(ev)
		return ids, true
	}
	ids.trace = row.str(TraceIDKey)
	run := tracectx.RunSpanID(ids.trace, *ev.RunID)
	callID := row.str("span_id")
	switch {
	case ev.Action == runTraceStartAction:
		ids.span = run
		ids.linkTrace, ids.linkSpan, _ = tracectx.Strict(correlationID(ev.Data))
	case ev.Action == egress.CallEndAction && tracectx.ValidSpanID(callID):
		ids.span, ids.parent = callID, run
	case (ev.Action == "egress.allow" || ev.Action == "egress.deny") && tracectx.ValidSpanID(callID):
		ids.span, ids.parent = eventSpanID(ev), callID
	default:
		ids.span, ids.parent = eventSpanID(ev), run
	}
	return ids, true
}

// runTraceStartAction is the audit action of a traced run's first row, the run span's.
const runTraceStartAction = "run.trace.start"

// eventSpanID is the first 8 bytes of SHA-256(event id); a row with no event id hashes its run id, action and
// time instead.
func eventSpanID(ev types.AuditEvent) string {
	seed := ev.ID[:]
	if ev.ID == uuid.Nil {
		seed = []byte(ev.RunID.String() + "|" + ev.Action + "|" + strconv.FormatInt(ev.Time.UnixNano(), 10))
	}
	sum := sha256.Sum256(seed)
	var sid [8]byte
	copy(sid[:], sum[:8])
	if sid == ([8]byte{}) {
		sid[7] = 1 // an all-zero span id is invalid
	}
	return hex.EncodeToString(sid[:])
}

// The OTLP/HTTP JSON subset of ExportTraceServiceRequest the sink writes. The
// ids are lowercase hex strings, as the protocol's JSON mapping requires.

type otlpAnyValue struct {
	StringValue *string `json:"stringValue,omitempty"`
	IntValue    string  `json:"intValue,omitempty"` // OTLP/JSON writes an int64 as a decimal string
	BoolValue   *bool   `json:"boolValue,omitempty"`
}

type otlpSpanAttr struct {
	Key   string       `json:"key"`
	Value otlpAnyValue `json:"value"`
}

type otlpSpanEvent struct {
	TimeUnixNano string `json:"timeUnixNano"`
	Name         string `json:"name"`
}

type otlpSpanLink struct {
	TraceID    string         `json:"traceId"`
	SpanID     string         `json:"spanId"`
	Attributes []otlpSpanAttr `json:"attributes,omitempty"`
}

type otlpStatus struct {
	Code int `json:"code"` // 2 = STATUS_CODE_ERROR
}

func strAttr(key, v string) otlpSpanAttr { return otlpSpanAttr{key, otlpAnyValue{StringValue: &v}} }
func intAttr(key string, v int64) otlpSpanAttr {
	return otlpSpanAttr{key, otlpAnyValue{IntValue: strconv.FormatInt(v, 10)}}
}
func boolAttr(key string, v bool) otlpSpanAttr { return otlpSpanAttr{key, otlpAnyValue{BoolValue: &v}} }

type otlpSpan struct {
	TraceID           string          `json:"traceId"`
	SpanID            string          `json:"spanId"`
	ParentSpanID      string          `json:"parentSpanId,omitempty"`
	Flags             uint32          `json:"flags,omitempty"`
	Name              string          `json:"name"`
	Kind              int             `json:"kind"`
	StartTimeUnixNano string          `json:"startTimeUnixNano"`
	EndTimeUnixNano   string          `json:"endTimeUnixNano"`
	Attributes        []otlpSpanAttr  `json:"attributes"`
	Events            []otlpSpanEvent `json:"events,omitempty"`
	Links             []otlpSpanLink  `json:"links,omitempty"`
	Status            *otlpStatus     `json:"status,omitempty"`
}

type otlpScopeSpans struct {
	Scope struct {
		Name string `json:"name"`
	} `json:"scope"`
	Spans []otlpSpan `json:"spans"`
}

type otlpResourceSpans struct {
	Resource struct {
		Attributes []otlpAttr `json:"attributes"`
	} `json:"resource"`
	ScopeSpans []otlpScopeSpans `json:"scopeSpans"`
}

type otlpTracesRequest struct {
	ResourceSpans []otlpResourceSpans `json:"resourceSpans"`
}

// spanKindInternal is OTLP's SPAN_KIND_INTERNAL.
const spanKindInternal = 1

// plainSpan turns a run-scoped audit row into a zero-length span named for its action.
func plainSpan(ev types.AuditEvent, ids traceIDs) otlpSpan {
	ts := strconv.FormatInt(ev.Time.UnixNano(), 10)
	return otlpSpan{
		TraceID:           ids.trace,
		SpanID:            ids.span,
		ParentSpanID:      ids.parent,
		Name:              ev.Action,
		Kind:              spanKindInternal,
		StartTimeUnixNano: ts,
		EndTimeUnixNano:   ts,
		Attributes:        baseAttrs(ev),
	}
}

// span builds the span of a run-scoped row: a call, a decision or the run's own of a traced run, else the plain one.
func span(ev types.AuditEvent, ids traceIDs, row spanRow) otlpSpan {
	if row == nil {
		return plainSpan(ev, ids)
	}
	switch ev.Action {
	case runTraceStartAction:
		return runSpan(ev, ids, row)
	case "egress.allow", "egress.deny", "egress.hold":
		return decisionSpan(ev, ids, row)
	case egress.CallEndAction:
		if ids.span == row.str("span_id") && !row.has("call_invalid") {
			if s, ok := callSpan(ev, ids, row); ok {
				return s
			}
		}
	}
	return tracedSpan(ev, ids, row)
}

// w3cSampled is the W3C trace-flags sampled bit: the producer's decision to record, not a retention promise. Each
// span Wardyn builds from a row and exports carries it, as does each log record carrying that span's ids, because
// Wardyn records every row. A record with no ids, and every relayed sandbox span, keep their own flags.
const w3cSampled = 0x01

// encodeOTLPSpans serialises the run-scoped rows of batch as one
// ExportTraceServiceRequest, with the resource the logs request carries. n is the
// number of spans; a batch with no run-scoped row yields n == 0 and no body.
func encodeOTLPSpans(batch []types.AuditEvent, resource []otlpAttr) (body []byte, n int, err error) {
	spans := make([]otlpSpan, 0, len(batch))
	for i := range batch {
		row := tracedRow(batch[i])
		if ids, ok := idsOf(batch[i], row); ok {
			sp := span(batch[i], ids, row)
			sp.Flags = w3cSampled
			spans = append(spans, sp)
		}
	}
	if len(spans) == 0 {
		return nil, 0, nil
	}
	var rs otlpResourceSpans
	rs.Resource.Attributes = resource
	var scope otlpScopeSpans
	scope.Scope.Name = "wardynd"
	scope.Spans = spans
	rs.ScopeSpans = []otlpScopeSpans{scope}
	body, err = json.Marshal(otlpTracesRequest{ResourceSpans: []otlpResourceSpans{rs}})
	return body, len(spans), err
}
