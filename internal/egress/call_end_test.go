// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package egress

import (
	"encoding/json"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
)

var callNow = time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)

// validCall is a complete, answered, metered call.
func validCall() *CallEnd {
	answered := callNow.Add(-3 * time.Second)
	return &CallEnd{
		SpanID:       "00f067aa0ba902b7",
		Context:      CallContextRun,
		StartedAt:    callNow.Add(-5 * time.Second),
		SentAt:       callNow.Add(-4 * time.Second),
		AnsweredAt:   &answered,
		EndedAt:      callNow.Add(-2 * time.Second),
		Status:       200,
		Ending:       CallEndingComplete,
		Stream:       true,
		RequestModel: "claude-opus-5-5",
		Usage: &ModelUsage{
			CallID: uuid.MustParse("11111111-2222-3333-4444-555555555555"), Vendor: "anthropic", Host: "api.anthropic.com",
			Model: "claude-opus-5-5", Input: 10, Output: 5, CacheRead: 3, CacheWrite: 2, Reasoning: 1, State: "counted",
		},
	}
}

func TestCallEndValid(t *testing.T) {
	if !validCall().Valid(callNow) {
		t.Fatal("a full valid record was refused")
	}
	var nilEnd *CallEnd
	if nilEnd.Valid(callNow) {
		t.Error("a nil record is valid")
	}
	at := func(d time.Duration) *time.Time { v := callNow.Add(d); return &v }
	cases := []struct {
		name string
		edit func(c *CallEnd)
	}{
		{"span id not hex", func(c *CallEnd) { c.SpanID = "xyz" }},
		{"span id all zero", func(c *CallEnd) { c.SpanID = "0000000000000000" }},
		{"unknown context", func(c *CallEnd) { c.Context = "other" }},
		{"unknown ending", func(c *CallEnd) { c.Ending = "other" }},
		{"status with no answer", func(c *CallEnd) { c.AnsweredAt = nil }},
		{"answer with no status", func(c *CallEnd) { c.Status = 0 }},
		{"status below 100", func(c *CallEnd) { c.Status = 99 }},
		{"status above 599", func(c *CallEnd) { c.Status = 600 }},
		{"complete with no answer", func(c *CallEnd) { c.AnsweredAt, c.Status = nil, 0 }},
		{"cut with no answer", func(c *CallEnd) { c.AnsweredAt, c.Status, c.Ending = nil, 0, CallEndingCut }},
		{"refused with no answer", func(c *CallEnd) { c.AnsweredAt, c.Status, c.Ending = nil, 0, CallEndingRefused }},
		{"zero start", func(c *CallEnd) { c.StartedAt = time.Time{} }},
		{"sent before start", func(c *CallEnd) { c.SentAt = c.StartedAt.Add(-time.Second) }},
		{"ended before sent", func(c *CallEnd) { c.EndedAt = c.SentAt.Add(-time.Second) }},
		{"answered before sent", func(c *CallEnd) { c.AnsweredAt = at(-4*time.Second - time.Millisecond) }},
		{"answered after end", func(c *CallEnd) { c.AnsweredAt = at(-time.Second) }},
		{"ends in the future", func(c *CallEnd) { c.EndedAt = callNow.Add(6 * time.Minute) }},
		{"lasts over seven days", func(c *CallEnd) { c.StartedAt, c.SentAt = callNow.Add(-8*24*time.Hour), callNow.Add(-8*24*time.Hour) }},
		{"tool too long", func(c *CallEnd) { c.Usage, c.Tool = nil, strings.Repeat("a", 257) }},
		{"request model too long", func(c *CallEnd) { c.RequestModel = strings.Repeat("a", 257) }},
		{"tool and usage", func(c *CallEnd) { c.Tool = "search" }},
		{"unknown vendor", func(c *CallEnd) { c.Usage.Vendor = "other" }},
		{"usage model too long", func(c *CallEnd) { c.Usage.Model = strings.Repeat("a", 257) }},
		{"usage host too long", func(c *CallEnd) { c.Usage.Host = strings.Repeat("a", 254) }},
		{"usage reason too long", func(c *CallEnd) { c.Usage.Reason = strings.Repeat("a", 65) }},
		{"unknown usage state", func(c *CallEnd) { c.Usage.State = "other" }},
		{"negative input", func(c *CallEnd) { c.Usage.Input = -1 }},
		{"negative reasoning", func(c *CallEnd) { c.Usage.Reasoning = -1 }},
		{"uncounted with a count", func(c *CallEnd) { c.Usage.State = "uncounted" }},
		{"nil call id", func(c *CallEnd) { c.Usage.CallID = uuid.Nil }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := validCall()
			tc.edit(c)
			if c.Valid(callNow) {
				t.Errorf("%+v was accepted", c)
			}
		})
	}
	// Edges that stay valid: a send that failed with no answer, a tool call, an uncounted call with no counts.
	failed := validCall()
	failed.AnsweredAt, failed.Status, failed.Ending, failed.Usage = nil, 0, CallEndingError, nil
	tool := validCall()
	tool.Usage, tool.Tool = nil, "search"
	uncounted := validCall()
	uncounted.Usage = &ModelUsage{CallID: uuid.New(), Vendor: "openai", State: "uncounted", Reason: "no_usage"}
	for name, c := range map[string]*CallEnd{"failed send": failed, "tool": tool, "uncounted": uncounted} {
		if !c.Valid(callNow) {
			t.Errorf("%s was refused", name)
		}
	}
}

func TestCallEndAuditFields(t *testing.T) {
	data := map[string]any{}
	validCall().AuditFields(data, callNow)
	want := []string{"answered_at", "context", "duration_ms", "ended_at", "ending", "request_model", "sent_at", "span_id", "started_at", "status", "stream", "usage"}
	if got := slices.Sorted(maps.Keys(data)); !slices.Equal(got, want) {
		t.Fatalf("keys = %v, want %v", got, want)
	}
	if data["duration_ms"] != int64(3000) || data["started_at"] != "2026-12-01T11:59:55Z" || data["status"] != 200 {
		t.Errorf("data = %v", data)
	}
	raw, err := json.Marshal(data["usage"])
	if err != nil {
		t.Fatal(err)
	}
	var usage map[string]any
	if err := json.Unmarshal(raw, &usage); err != nil {
		t.Fatal(err)
	}
	wantUsage := []string{"cache_read_tokens", "cache_write_tokens", "call_id", "host", "input_tokens", "model", "output_tokens", "reasoning_tokens", "state", "vendor"}
	if got := slices.Sorted(maps.Keys(usage)); !slices.Equal(got, wantUsage) {
		t.Errorf("usage keys = %v, want %v", got, wantUsage)
	}

	// A call with no answer, tool or stream writes none of those keys.
	bare := validCall()
	bare.AnsweredAt, bare.Status, bare.Ending, bare.Usage, bare.Stream, bare.RequestModel, bare.Tool = nil, 0, CallEndingError, nil, false, "", "search"
	data = map[string]any{}
	bare.AuditFields(data, callNow)
	wantBare := []string{"context", "duration_ms", "ended_at", "ending", "sent_at", "span_id", "started_at", "tool"}
	if got := slices.Sorted(maps.Keys(data)); !slices.Equal(got, wantBare) {
		t.Errorf("bare keys = %v, want %v", got, wantBare)
	}

	for name, c := range map[string]*CallEnd{"nil": nil, "invalid": {SpanID: "bad", Tool: "x"}} {
		data = map[string]any{}
		c.AuditFields(data, callNow)
		if len(data) != 1 || data["call_invalid"] != true {
			t.Errorf("%s record wrote %v, want only call_invalid: true", name, data)
		}
	}
}

func TestCallEndOutcome(t *testing.T) {
	edit := func(f func(c *CallEnd)) *CallEnd { c := validCall(); f(c); return c }
	cases := []struct {
		name string
		c    *CallEnd
		want string
	}{
		{"complete 200", validCall(), "success"},
		{"complete 404", edit(func(c *CallEnd) { c.Status = 404 }), "failure"},
		{"cut 200", edit(func(c *CallEnd) { c.Ending = CallEndingCut }), "failure"},
		{"error", edit(func(c *CallEnd) { c.AnsweredAt, c.Status, c.Ending = nil, 0, CallEndingError }), "failure"},
		{"refused", edit(func(c *CallEnd) { c.Ending = CallEndingRefused }), "failure"},
		{"invalid", edit(func(c *CallEnd) { c.SpanID = "" }), "failure"},
		{"nil", nil, "failure"},
	}
	for _, tc := range cases {
		if got := tc.c.AuditOutcome(callNow); got != tc.want {
			t.Errorf("%s: outcome %q, want %q", tc.name, got, tc.want)
		}
	}
}
