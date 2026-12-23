// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/audit"
	"github.com/cjohnstoniv/wardyn/internal/egress"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

const reserveDoor = "/api/v1/internal/egress/reserve"

// reserveBody is a reservation carrying every field.
func reserveBody(id, approval uuid.UUID) string {
	return `{"id":"` + id.String() + `","host":"api.example.com","port":443,"method":"POST","path":"/v1/things",` +
		`"cause":"approval","approval_id":"` + approval.String() + `","span_id":"00f067aa0ba902b7","gateway_call_id":"gw-1"}`
}

// reserveRows are the egress.reserve rows the harness's audit recorded.
func reserveRows(h *harness) []types.AuditEvent {
	var rows []types.AuditEvent
	for _, ev := range h.audit.snapshot() {
		if ev.Action == egressReserveAction {
			rows = append(rows, ev)
		}
	}
	return rows
}

// A reservation is answered 202 only after its row was kept: one egress.reserve row, under the proxy's id and the
// token's run, with every field the proxy sent.
func TestEgressReserveKeepsRowBeforeAnswer(t *testing.T) {
	h := newHarness(t)
	runID, id, approval := uuid.New(), uuid.New(), uuid.New()
	w := do(t, h.srv, http.MethodPost, reserveDoor, h.mintRunToken(t, runID), reserveBody(id, approval))
	if w.Code != http.StatusAccepted {
		t.Fatalf("reserve = %d %s, want 202", w.Code, w.Body.String())
	}
	rows := reserveRows(h)
	if len(rows) != 1 {
		t.Fatalf("egress.reserve rows = %d, want 1", len(rows))
	}
	ev := rows[0]
	if ev.ID != id || ev.RunID == nil || *ev.RunID != runID || ev.ActorType != types.ActorAgent || ev.Target != "api.example.com" || ev.Outcome != "success" {
		t.Errorf("row = id %s run %v actor %s target %q outcome %q, want the posted id, the token's run, the agent, the host and success",
			ev.ID, ev.RunID, ev.ActorType, ev.Target, ev.Outcome)
	}
	var data map[string]any
	if err := json.Unmarshal(ev.Data, &data); err != nil {
		t.Fatal(err)
	}
	want := map[string]any{"id": id.String(), "host": "api.example.com", "port": float64(443), "method": "POST", "path": "/v1/things",
		"cause": "approval", "approval_id": approval.String(), "span_id": "00f067aa0ba902b7", "gateway_call_id": "gw-1"}
	for k, v := range want {
		if data[k] != v {
			t.Errorf("data[%s] = %v, want %v", k, data[k], v)
		}
	}
}

// When the audit store cannot keep the row, the answer is the decision door's retryable 503, never a 202.
func TestEgressReserveAnswers503WhenAuditCannotKeep(t *testing.T) {
	h := newHarness(t)
	h.srv.cfg.Audit = failingAuditRecorder{}
	w := do(t, h.srv, http.MethodPost, reserveDoor, h.mintRunToken(t, uuid.New()), reserveBody(uuid.New(), uuid.New()))
	if w.Code != http.StatusServiceUnavailable || reasonOf(t, w) != reasonInternalDecisionUnrecorded {
		t.Fatalf("reserve = %d %s, want 503 %s", w.Code, w.Body.String(), reasonInternalDecisionUnrecorded)
	}
}

// A server with no audit recorder keeps no row, so it answers the same retryable 503 and never a 202.
func TestEgressReserveAnswers503WithoutRecorder(t *testing.T) {
	h := newHarness(t)
	h.srv.cfg.Audit = nil
	w := do(t, h.srv, http.MethodPost, reserveDoor, h.mintRunToken(t, uuid.New()), reserveBody(uuid.New(), uuid.New()))
	if w.Code != http.StatusServiceUnavailable || reasonOf(t, w) != reasonInternalDecisionUnrecorded {
		t.Fatalf("reserve = %d %s, want 503 %s", w.Code, w.Body.String(), reasonInternalDecisionUnrecorded)
	}
}

// heldChain is a batch recorder that holds an event whose id it already stored, as the store does under a decision
// replay.
type heldChain struct {
	mu     sync.Mutex
	stored map[uuid.UUID]types.AuditEvent
}

func (c *heldChain) Record(ctx context.Context, ev types.AuditEvent) error {
	return c.RecordBatch(ctx, []types.AuditEvent{ev})
}

func (c *heldChain) RecordBatch(ctx context.Context, evs []types.AuditEvent) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, ev := range evs {
		if _, ok := c.stored[ev.ID]; ok {
			audit.NoteBatch(ctx, ev.ID, audit.BatchHeld)
			continue
		}
		c.stored[ev.ID] = ev
		audit.NoteBatch(ctx, ev.ID, audit.BatchAppended)
	}
	return nil
}

// The same reservation posted twice is one row and two 202s.
func TestEgressReserveReplayWritesOneRow(t *testing.T) {
	h := newHarness(t)
	chain := &heldChain{stored: map[uuid.UUID]types.AuditEvent{}}
	h.srv.cfg.Audit = chain
	tok, body := h.mintRunToken(t, uuid.New()), reserveBody(uuid.New(), uuid.New())
	for i := range 2 {
		if w := do(t, h.srv, http.MethodPost, reserveDoor, tok, body); w.Code != http.StatusAccepted {
			t.Fatalf("post %d = %d %s, want 202", i+1, w.Code, w.Body.String())
		}
	}
	n := 0
	for _, ev := range chain.stored {
		if ev.Action == egressReserveAction {
			n++
		}
	}
	if n != 1 {
		t.Fatalf("stored egress.reserve rows = %d, want 1", n)
	}
}

// The body is decoded strictly: a field it does not name, a cause outside the four, a path with a query, a missing id
// or host, and a span id that is not one are each a 400, and write no row.
func TestEgressReserveRefusesUnknownCauseAndFields(t *testing.T) {
	h := newHarness(t)
	tok := h.mintRunToken(t, uuid.New())
	id := uuid.NewString()
	for name, body := range map[string]string{
		"unknown field": `{"id":"` + id + `","host":"a.test","port":443,"method":"GET","path":"/","cause":"mutating","run_id":"` + id + `"}`,
		"unknown cause": `{"id":"` + id + `","host":"a.test","port":443,"method":"GET","path":"/","cause":"other"}`,
		"no cause":      `{"id":"` + id + `","host":"a.test","port":443,"method":"GET","path":"/"}`,
		"query in path": `{"id":"` + id + `","host":"a.test","port":443,"method":"GET","path":"/x?token=1","cause":"mutating"}`,
		"no id":         `{"host":"a.test","port":443,"method":"GET","path":"/","cause":"mutating"}`,
		"no host":       `{"id":"` + id + `","port":443,"method":"GET","path":"/","cause":"mutating"}`,
		"bad span id":   `{"id":"` + id + `","host":"a.test","port":443,"method":"GET","path":"/","cause":"mutating","span_id":"nope"}`,
		"bad port":      `{"id":"` + id + `","host":"a.test","port":70000,"method":"GET","path":"/","cause":"mutating"}`,
		"two values":    `{"id":"` + id + `","host":"a.test","cause":"mutating"} {}`,
		"too large":     `{"id":"` + id + `","host":"` + strings.Repeat("a", maxEgressReserveBody) + `","cause":"mutating"}`,
	} {
		w := do(t, h.srv, http.MethodPost, reserveDoor, tok, body)
		if w.Code != http.StatusBadRequest || reasonOf(t, w) != reasonInternalDecisionLogInvalid {
			t.Errorf("%s: %d %s, want 400 %s", name, w.Code, w.Body.String(), reasonInternalDecisionLogInvalid)
		}
	}
	if n := len(reserveRows(h)); n != 0 {
		t.Errorf("egress.reserve rows = %d after refused posts, want 0", n)
	}
}

// A decision row carries the reservation its send was reserved under.
func TestDecisionRowCarriesReservation(t *testing.T) {
	h := newHarness(t)
	reservation := uuid.New()
	body, _ := json.Marshal(egress.DecisionLog{
		Request:  egress.Request{Host: "api.example.com", Port: 443, Method: http.MethodPost, Time: time.Now().Add(-time.Second)},
		Decision: egress.Allow, RuleSource: "policy:allowed", Reservation: &reservation,
	})
	if w := do(t, h.srv, http.MethodPost, "/api/v1/internal/decisions", h.mintRunToken(t, uuid.New()), string(body)); w.Code != http.StatusAccepted {
		t.Fatalf("decision = %d %s, want 202", w.Code, w.Body.String())
	}
	for _, ev := range h.audit.snapshot() {
		if ev.Action != "egress.allow" {
			continue
		}
		var data map[string]any
		if err := json.Unmarshal(ev.Data, &data); err != nil {
			t.Fatal(err)
		}
		if data["reservation"] != reservation.String() {
			t.Errorf("data[reservation] = %v, want %s", data["reservation"], reservation)
		}
		return
	}
	t.Fatal("no egress.allow row recorded")
}
