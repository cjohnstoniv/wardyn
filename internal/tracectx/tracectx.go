// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

// Package tracectx holds the W3C Trace Context ids Wardyn writes and reads: a run's trace id, the run span, a
// call span, and whether a sandbox request's own traceparent is usable. Parsing is the OpenTelemetry propagator's.
package tracectx

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"strings"

	"github.com/google/uuid"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/trace"
)

const traceparentHeader = "traceparent"

// ValidTraceID reports whether s is 32 lowercase hex digits, not all zero.
func ValidTraceID(s string) bool { return validHex(s, 32) }

// ValidSpanID reports whether s is 16 lowercase hex digits, not all zero.
func ValidSpanID(s string) bool { return validHex(s, 16) }

// validHex reports whether s is n lowercase hex digits, not all zero.
func validHex(s string, n int) bool {
	if len(s) != n {
		return false
	}
	nonZero := false
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
		if c != '0' {
			nonZero = true
		}
	}
	return nonZero
}

// NewTraceID is 16 bytes from crypto/rand as lowercase hex, never all zero.
func NewTraceID() string { return randomHex(16) }

// NewSpanID is 8 bytes from crypto/rand as lowercase hex, never all zero.
func NewSpanID() string { return randomHex(8) }

func randomHex(n int) string {
	b := make([]byte, n)
	for {
		// rand.Read does not return an error: it aborts the program when the system has no randomness.
		_, _ = rand.Read(b)
		if !allZero(b) {
			return hex.EncodeToString(b)
		}
	}
}

func allZero(b []byte) bool {
	for _, c := range b {
		if c != 0 {
			return false
		}
	}
	return true
}

// RunSpanID is the run span's id: the first 8 bytes of SHA-256("wardyn.run_span", 0x00, the trace id's 16 bytes,
// the run id's 16 bytes), with the last byte set to 1 when all eight are zero. "" when traceID is not valid.
func RunSpanID(traceID string, runID uuid.UUID) string {
	if !ValidTraceID(traceID) {
		return ""
	}
	tid, err := hex.DecodeString(traceID)
	if err != nil {
		return ""
	}
	h := sha256.New()
	h.Write([]byte("wardyn.run_span"))
	h.Write([]byte{0})
	h.Write(tid)
	h.Write(runID[:])
	sum := h.Sum(nil)[:8]
	if allZero(sum) {
		sum[7] = 1
	}
	return hex.EncodeToString(sum)
}

// Traceparent is "00-<traceID>-<spanID>-01". Wardyn records every span it names, so the sampled flag is always set.
func Traceparent(traceID, spanID string) string {
	return "00-" + traceID + "-" + spanID + "-01"
}

// Strict reads a correlation id as a traceparent under the audit sinks' rule: "00-<32 hex>-<16 hex>-<2 hex>",
// lowercase only, version 00, trace id and parent id not all zero. The sink uses it for the run span's link only.
func Strict(s string) (traceID, parentID string, ok bool) {
	parts := strings.Split(s, "-")
	if len(parts) != 4 || parts[0] != "00" || len(parts[3]) != 2 || !lowerHex(parts[3]) {
		return "", "", false
	}
	if !ValidTraceID(parts[1]) || !ValidSpanID(parts[2]) {
		return "", "", false
	}
	return parts[1], parts[2], true
}

func lowerHex(s string) bool {
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

// Inbound is what a request's own traceparent says. Its ids are for comparison only: Wardyn never records them.
type Inbound struct {
	Present bool   // at least one traceparent header was sent
	Valid   bool   // exactly one traceparent header, and the propagator accepts it
	TraceID string // set when Valid
}

// carrier hands the propagator the one traceparent value and never a tracestate.
type carrier string

func (c carrier) Get(key string) string {
	if key == traceparentHeader {
		return string(c)
	}
	return ""
}
func (carrier) Set(string, string) {}
func (carrier) Keys() []string     { return []string{traceparentHeader} }

// FromHeader reads h's traceparent with propagation.TraceContext. Two or more traceparent headers, or one holding a
// comma, are not Valid. tracestate is never read.
func FromHeader(h http.Header) Inbound {
	values := h.Values(traceparentHeader)
	in := Inbound{Present: len(values) > 0}
	if len(values) != 1 || strings.Contains(values[0], ",") {
		return in
	}
	sc := trace.SpanContextFromContext(propagation.TraceContext{}.Extract(context.Background(), carrier(values[0])))
	if sc.IsValid() {
		in.Valid, in.TraceID = true, sc.TraceID().String()
	}
	return in
}
