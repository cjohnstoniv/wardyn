// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package egress

import (
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/tracectx"
)

// CallEndAction is the audit action of a call-end record: "egress." + CallEnded.
const CallEndAction = "egress.call.end"

const (
	maxCallEndSkew     = 5 * time.Minute
	maxCallEndDuration = 7 * 24 * time.Hour
	maxCallEndName     = 256
	maxCallEndHost     = 253
	maxCallEndReason   = 64
)

// Valid reports whether c is a call record wardynd can turn into a row and a span.
func (c *CallEnd) Valid(now time.Time) bool {
	if c == nil || !tracectx.ValidSpanID(c.SpanID) {
		return false
	}
	switch c.Context {
	case CallContextRun, CallContextMalformed, CallContextSigned, CallContextSandbox, CallContextForeign:
	default:
		return false
	}
	switch c.Ending {
	case CallEndingComplete, CallEndingCut, CallEndingError, CallEndingRefused:
	default:
		return false
	}
	if (c.Status == 0) != (c.AnsweredAt == nil) {
		return false
	}
	if c.AnsweredAt != nil && (c.Status < 100 || c.Status > 599) {
		return false
	}
	if c.Ending != CallEndingError && c.AnsweredAt == nil {
		return false
	}
	// A zero start is no time at all: it is not a span the sink can place.
	if c.StartedAt.IsZero() || c.SentAt.Before(c.StartedAt) || c.EndedAt.Before(c.SentAt) {
		return false
	}
	if c.AnsweredAt != nil && (c.AnsweredAt.Before(c.SentAt) || c.AnsweredAt.After(c.EndedAt)) {
		return false
	}
	if c.EndedAt.After(now.Add(maxCallEndSkew)) || c.EndedAt.Sub(c.StartedAt) > maxCallEndDuration {
		return false
	}
	if len(c.Tool) > maxCallEndName || len(c.RequestModel) > maxCallEndName || (c.Tool != "" && c.Usage != nil) {
		return false
	}
	return c.Usage == nil || c.Usage.validForCall()
}

// validForCall is the rule a call record's usage must meet.
func (u *ModelUsage) validForCall() bool {
	switch u.Vendor {
	case "anthropic", "openai", "bedrock", "ollama":
	default:
		return false
	}
	if len(u.Model) > maxCallEndName || len(u.Host) > maxCallEndHost || len(u.Reason) > maxCallEndReason || u.CallID == uuid.Nil {
		return false
	}
	counts := [...]int64{u.Input, u.Output, u.CacheRead, u.CacheWrite, u.Reasoning}
	for _, n := range counts {
		if n < 0 {
			return false
		}
		if n != 0 && u.State == "uncounted" {
			return false
		}
	}
	switch u.State {
	case "counted", "partial", "uncounted":
		return true
	}
	return false
}

// AuditFields writes c's fields into a call-end row's data. An invalid or nil record writes only call_invalid: true.
func (c *CallEnd) AuditFields(data map[string]any, now time.Time) {
	if !c.Valid(now) {
		data["call_invalid"] = true
		return
	}
	data["span_id"] = c.SpanID
	data["context"] = c.Context
	data["started_at"] = c.StartedAt.UTC().Format(time.RFC3339Nano)
	data["sent_at"] = c.SentAt.UTC().Format(time.RFC3339Nano)
	data["ended_at"] = c.EndedAt.UTC().Format(time.RFC3339Nano)
	if c.AnsweredAt != nil {
		data["answered_at"] = c.AnsweredAt.UTC().Format(time.RFC3339Nano)
	}
	data["duration_ms"] = c.EndedAt.Sub(c.StartedAt).Milliseconds()
	if c.Status != 0 {
		data["status"] = c.Status
	}
	data["ending"] = c.Ending
	if c.Stream {
		data["stream"] = true
	}
	if c.RequestModel != "" {
		data["request_model"] = c.RequestModel
	}
	if c.Tool != "" {
		data["tool"] = c.Tool
	}
	if c.Usage != nil {
		data["usage"] = *c.Usage
	}
}

// AuditOutcome is success for a valid, complete call answered below 400, else failure.
func (c *CallEnd) AuditOutcome(now time.Time) string {
	if c.Valid(now) && c.Ending == CallEndingComplete && c.Status < 400 {
		return "success"
	}
	return "failure"
}
