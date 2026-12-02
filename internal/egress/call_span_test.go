// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package egress

import (
	"encoding/json"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
)

var spanT0 = time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)

// sentSpan is a span that was taken, prepared and sent.
func sentSpan(t *testing.T) *CallSpan {
	t.Helper()
	c := NewCallSpan(spanT0, uuid.Nil)
	if !c.Prepare("00f067aa0ba902b7", CallContextRun) {
		t.Fatal("Prepare refused a fresh span")
	}
	c.Sent(spanT0.Add(time.Millisecond))
	return c
}

func TestCallSpan_NilSafe(t *testing.T) {
	var c *CallSpan
	if c.Prepare("a", "run") || c.ID() != "" || c.Context() != "" {
		t.Fatal("nil span returned a value")
	}
	c.Sent(spanT0)
	c.Answered(spanT0, 200, true, true)
	c.SendFailed()
	c.BodyEnded(true)
	c.NoteModel("m", true)
	c.NoteTool("t")
	d := &DecisionLog{Decision: Allow}
	c.NoteRow(d)
	if d.SpanID != "" {
		t.Fatal("nil span stamped a row")
	}
	if rec, ok := c.End(uuid.New(), false, spanT0); ok || rec.Call != nil {
		t.Fatal("nil span ended a record")
	}
}

func TestCallSpan_PrepareOnce(t *testing.T) {
	c := NewCallSpan(spanT0, uuid.Nil)
	if !c.Prepare("aaaaaaaaaaaaaaaa", CallContextRun) {
		t.Fatal("first Prepare returned false")
	}
	if c.Prepare("bbbbbbbbbbbbbbbb", CallContextForeign) {
		t.Fatal("second Prepare returned true")
	}
	if c.ID() != "aaaaaaaaaaaaaaaa" || c.Context() != CallContextRun {
		t.Fatalf("second Prepare changed the span: %q %q", c.ID(), c.Context())
	}
}

func TestCallSpan_PreparedNeverSentEndsNothing(t *testing.T) {
	c := NewCallSpan(spanT0, uuid.Nil)
	c.Prepare("00f067aa0ba902b7", CallContextRun)
	d := &DecisionLog{Decision: Deny, Request: Request{Host: "h"}}
	c.NoteRow(d)
	if d.SpanID != "" {
		t.Fatalf("a row before Sent got span id %q", d.SpanID)
	}
	if _, ok := c.End(uuid.New(), false, spanT0); ok {
		t.Fatal("a prepared, never sent span ended a record")
	}
}

func TestCallSpan_SentFirstWins(t *testing.T) {
	c := NewCallSpan(spanT0, uuid.Nil)
	c.Sent(spanT0.Add(time.Second)) // before Prepare: nothing
	if _, ok := c.End(uuid.New(), false, spanT0); ok {
		t.Fatal("Sent before Prepare took effect")
	}
	c.Prepare("00f067aa0ba902b7", CallContextRun)
	first := spanT0.Add(2 * time.Second)
	c.Sent(first)
	c.Sent(spanT0.Add(3 * time.Second))
	rec, ok := c.End(uuid.New(), false, spanT0.Add(4*time.Second))
	if !ok || !rec.Call.SentAt.Equal(first) {
		t.Fatalf("SentAt = %v, want %v (ok=%v)", rec.Call, first, ok)
	}
}

func TestCallSpan_RowsBeforeSentGetNoSpanID(t *testing.T) {
	c := NewCallSpan(spanT0, uuid.Nil)
	c.Prepare("00f067aa0ba902b7", CallContextRun)
	before := &DecisionLog{Decision: Allow, Request: Request{Host: "early"}}
	c.NoteRow(before)
	c.Sent(spanT0)
	after := &DecisionLog{Decision: Allow, Request: Request{Host: "late", Port: 443, Method: "GET"}}
	c.NoteRow(after)
	if before.SpanID != "" || after.SpanID != "00f067aa0ba902b7" {
		t.Fatalf("span ids: before %q, after %q", before.SpanID, after.SpanID)
	}
	rec, _ := c.End(uuid.New(), false, spanT0)
	if rec.Request.Host != "late" {
		t.Fatalf("the row before Sent named the host: %q", rec.Request.Host)
	}
}

func TestCallSpan_UsageRowGetsNoSpanID(t *testing.T) {
	c := sentSpan(t)
	u := &DecisionLog{Decision: Allow, RuleSource: "llm:usage", Usage: &ModelUsage{Model: "m", Input: 7, Output: 9}}
	c.NoteRow(u)
	if u.SpanID != "" {
		t.Fatalf("usage row got span id %q", u.SpanID)
	}
	rec, _ := c.End(uuid.New(), false, spanT0)
	if rec.Call.Usage == nil || rec.Call.Usage.Input != 7 || rec.Call.Usage.Output != 9 {
		t.Fatalf("usage = %+v", rec.Call.Usage)
	}
	if rec.Request.Host != "" {
		t.Fatal("a usage row gave the span its host")
	}
}

func TestCallSpan_ReservationCarried(t *testing.T) {
	res := uuid.New()
	c := NewCallSpan(spanT0, res)
	c.Prepare("00f067aa0ba902b7", CallContextRun)
	c.Sent(spanT0)
	rec, _ := c.End(uuid.New(), false, spanT0)
	if rec.Request.AuditReservation != res {
		t.Fatalf("reservation = %v, want %v", rec.Request.AuditReservation, res)
	}
	n := sentSpan(t)
	rec, _ = n.End(uuid.New(), false, spanT0)
	if rec.Request.AuditReservation != uuid.Nil {
		t.Fatalf("reservation = %v, want the zero id", rec.Request.AuditReservation)
	}
}

func TestCallSpan_FirstRowGivesHostNeverPath(t *testing.T) {
	c := sentSpan(t)
	c.NoteRow(&DecisionLog{Decision: Allow, RuleSource: "policy:allowlist",
		Request: Request{Host: "api.example.com", Port: 443, Method: "POST", Path: "/r/PATHMARKER"}})
	c.NoteRow(&DecisionLog{Decision: Allow, Request: Request{Host: "other.example.com", Port: 80, Method: "GET"}})
	runID := uuid.New()
	rec, ok := c.End(runID, true, spanT0.Add(time.Second))
	if !ok {
		t.Fatal("End returned false")
	}
	r := rec.Request
	if r.Host != "api.example.com" || r.Port != 443 || r.Method != "POST" || r.Path != "" {
		t.Fatalf("request = %+v", r)
	}
	if r.RunID != runID || !r.Relayed || !r.Time.Equal(spanT0.Add(time.Second)) || rec.RuleSource != "policy:allowlist" {
		t.Fatalf("record = %+v", rec)
	}
	b, err := json.Marshal(rec)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(b), "PATHMARKER") {
		t.Fatalf("call record holds a path: %s", b)
	}
	if rec.Decision != CallEnded || rec.SpanID != "00f067aa0ba902b7" || rec.Call.SpanID != rec.SpanID {
		t.Fatalf("record = %+v", rec)
	}
}

func TestCallSpan_NoRowLeavesRequestEmpty(t *testing.T) {
	rec, ok := sentSpan(t).End(uuid.New(), false, spanT0)
	if !ok || rec.Request.Host != "" || rec.Request.Port != 0 || rec.Request.Method != "" {
		t.Fatalf("request = %+v ok=%v", rec.Request, ok)
	}
}

func TestCallSpan_Endings(t *testing.T) {
	later := spanT0.Add(time.Second)
	cases := []struct {
		name string
		run  func(c *CallSpan)
		want string
	}{
		{"refused", func(c *CallSpan) {
			c.Answered(later, 200, false, true)
			c.NoteRow(&DecisionLog{Decision: Deny})
		}, CallEndingRefused},
		{"deny before an answer is not refused", func(c *CallSpan) {
			c.NoteRow(&DecisionLog{Decision: Deny})
			c.Answered(later, 200, false, true)
			c.BodyEnded(true)
		}, CallEndingComplete},
		{"send failed", func(c *CallSpan) { c.SendFailed() }, CallEndingError},
		{"unanswered", func(*CallSpan) {}, CallEndingError},
		{"last send failed after an answer", func(c *CallSpan) {
			c.Answered(later, 200, false, false)
			c.SendFailed()
		}, CallEndingError},
		{"complete at EOF", func(c *CallSpan) {
			c.Answered(later, 200, false, true)
			c.BodyEnded(true)
		}, CallEndingComplete},
		{"complete with no body", func(c *CallSpan) { c.Answered(later, 204, false, false) }, CallEndingComplete},
		{"complete after a 101", func(c *CallSpan) { c.Answered(later, 101, false, false) }, CallEndingComplete},
		{"cut closed early", func(c *CallSpan) {
			c.Answered(later, 200, true, true)
			c.BodyEnded(false)
		}, CallEndingCut},
		{"cut never ended", func(c *CallSpan) { c.Answered(later, 200, false, true) }, CallEndingCut},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := sentSpan(t)
			tc.run(c)
			rec, ok := c.End(uuid.New(), false, later.Add(time.Second))
			if !ok || rec.Call.Ending != tc.want {
				t.Fatalf("ending = %v, want %s (ok=%v)", rec.Call, tc.want, ok)
			}
		})
	}
}

func TestCallSpan_LastAnswerWins(t *testing.T) {
	c := sentSpan(t)
	c.Answered(spanT0.Add(time.Second), 503, false, true)
	c.Answered(spanT0.Add(2*time.Second), 200, true, true)
	c.BodyEnded(true)
	rec, _ := c.End(uuid.New(), false, spanT0.Add(3*time.Second))
	if rec.Call.Status != 200 || rec.Call.AnsweredAt == nil || !rec.Call.AnsweredAt.Equal(spanT0.Add(2*time.Second)) || !rec.Call.Stream {
		t.Fatalf("call = %+v", rec.Call)
	}
}

func TestCallSpan_ModelAndToolRecorded(t *testing.T) {
	c := sentSpan(t)
	c.NoteModel("model-x", true)
	c.NoteModel("model-x", false)
	c.NoteTool("read_file")
	rec, _ := c.End(uuid.New(), false, spanT0)
	if rec.Call.RequestModel != "model-x" || !rec.Call.Stream || rec.Call.Tool != "read_file" {
		t.Fatalf("call = %+v", rec.Call)
	}
}

func TestCallSpan_Concurrent(t *testing.T) {
	c := sentSpan(t)
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(4)
		go func() { defer wg.Done(); c.NoteModel("m", i%2 == 0) }()
		go func() { defer wg.Done(); c.NoteRow(&DecisionLog{Decision: Allow, Request: Request{Host: "h"}}) }()
		go func() { defer wg.Done(); c.Answered(spanT0, 200, false, true) }()
		go func() { defer wg.Done(); c.BodyEnded(true) }()
	}
	wg.Wait()
	if _, ok := c.End(uuid.New(), false, spanT0); !ok {
		t.Fatal("End returned false")
	}
}

func TestCallSpan_UsageIsCopied(t *testing.T) {
	c := sentSpan(t)
	meter := &ModelUsage{Model: "m", Input: 5}
	c.NoteRow(&DecisionLog{Decision: Allow, Usage: meter})
	meter.Input = 999
	rec, _ := c.End(uuid.New(), false, spanT0)
	if rec.Call.Usage.Input != 5 {
		t.Fatalf("input = %d: the record aliases the meter", rec.Call.Usage.Input)
	}
	rec.Call.Usage.Input = 1
	rec2, _ := c.End(uuid.New(), false, spanT0)
	if rec2.Call.Usage.Input != 5 {
		t.Fatal("two records alias one usage")
	}
}

// A send that fails after an earlier send's answer was discarded leaves no status and no answer time, and a Deny
// written for the failed dial does not make the call refused; a Deny after a kept answer still does.
func TestCallSpan_FailedRetryDropsTheDiscardedAnswer(t *testing.T) {
	c := sentSpan(t)
	c.Answered(spanT0.Add(time.Second), 401, false, true)
	c.SendFailed()
	c.NoteRow(&DecisionLog{Decision: Deny, Request: Request{Host: "h"}})
	rec, ok := c.End(uuid.New(), false, spanT0.Add(2*time.Second))
	if !ok || rec.Call.Ending != CallEndingError || rec.Call.Status != 0 || rec.Call.AnsweredAt != nil {
		t.Fatalf("call = %+v (ok=%v), want ending error, no status, no answer time", rec.Call, ok)
	}
	k := sentSpan(t)
	k.Answered(spanT0.Add(time.Second), 403, false, true)
	k.NoteRow(&DecisionLog{Decision: Deny, Request: Request{Host: "h"}})
	if rec, _ := k.End(uuid.New(), false, spanT0.Add(2*time.Second)); rec.Call.Ending != CallEndingRefused || rec.Call.Status != 403 {
		t.Fatalf("a withheld final answer: call = %+v, want refused with its status", rec.Call)
	}
}
