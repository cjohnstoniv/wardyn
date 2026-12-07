// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// A refused request whose path holds an encoded NUL is stored: its egress.deny row is listed by GET /api/v1/audit with
// the NUL replaced and the change recorded, and a row already waiting in the audit spool with that path drains, so the
// spool holds nothing for it.
func TestPG_AuditSpool_NULPathDenyDrainsAndIsListed(t *testing.T) {
	e := newUnitAuditEnv(t)
	ctx := context.Background()
	sp, err := NewAuditSpool(filepath.Join(t.TempDir(), "audit-spool.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	ev := types.AuditEvent{ID: uuid.New(), Time: time.Now().UTC(), RunID: &e.runA, ActorType: types.ActorSystem, Actor: "proxy",
		Action: "egress.deny", Target: "evil.example", Outcome: "denied",
		Data: json.RawMessage(`{"host":"evil.example","method":"GET","path":"/a\u0000b","reason":"not_allowed"}`)}
	if err := sp.Append(ev); err != nil {
		t.Fatal(err)
	}
	if n, err := sp.Drain(ctx, store.Recorder{Pool: e.pool}, 10); err != nil || n != 1 {
		t.Fatalf("drain = %d, %v; want the NUL row drained", n, err)
	}
	if sp.Lines() != 0 {
		t.Errorf("the spool holds %d lines after the drain, want none", sp.Lines())
	}
	w := e.call(e.alice, http.MethodGet, "/api/v1/audit?run_id="+e.runA.String(), "")
	if w.Code != http.StatusOK {
		t.Fatalf("GET /api/v1/audit: %d %s", w.Code, w.Body.String())
	}
	var row *types.AuditEvent
	for _, r := range uaRows(t, "/api/v1/audit", w) {
		if r.ID == ev.ID {
			row = &r
		}
	}
	if row == nil {
		t.Fatalf("the egress.deny row with a NUL path is not in the audit list: %s", w.Body.String())
	}
	var data map[string]any
	if err := json.Unmarshal(row.Data, &data); err != nil {
		t.Fatal(err)
	}
	if data["path"] != "/a�b" || data["host"] != "evil.example" {
		t.Errorf("row data %s, want the path with U+FFFD for the NUL", row.Data)
	}
	if list, _ := data["sanitized"].([]any); len(list) != 1 || list[0] != "data/path" {
		t.Errorf("row data %s, want sanitized to name data/path", row.Data)
	}
}

// A row the spool set aside before a release stored a NUL path is re-fed from the quarantine file at the next start: it
// is listed for its run with the NUL replaced and the change recorded, and the file is gone.
func TestPG_AuditSpool_QuarantinedNULRowRefedAndListed(t *testing.T) {
	e := newUnitAuditEnv(t)
	sp, err := NewAuditSpool(filepath.Join(t.TempDir(), "audit-spool.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	ev := types.AuditEvent{ID: uuid.New(), Time: time.Now().UTC(), RunID: &e.runA, ActorType: types.ActorSystem, Actor: "proxy",
		Action: "egress.deny", Target: "evil.example", Outcome: "denied",
		Data: json.RawMessage(`{"host":"evil.example","method":"GET","path":"/a\u0000b","reason":"not_allowed"}`)}
	line, err := json.Marshal(spoolLine{AuditEvent: ev, DecisionReplay: true})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(sp.quarantinePath(), append(line, '\n'), 0o600); err != nil {
		t.Fatal(err)
	}
	if landed, left, err := sp.RetryQuarantine(context.Background(), store.Recorder{Pool: e.pool}); err != nil || landed != 1 || left != 0 {
		t.Fatalf("RetryQuarantine = %d, %d, %v; want the NUL row re-fed", landed, left, err)
	}
	if _, err := os.Stat(sp.quarantinePath()); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("quarantine file after the re-feed: %v, want it removed", err)
	}
	w := e.call(e.alice, http.MethodGet, "/api/v1/audit?run_id="+e.runA.String(), "")
	if w.Code != http.StatusOK {
		t.Fatalf("GET /api/v1/audit: %d %s", w.Code, w.Body.String())
	}
	var row *types.AuditEvent
	for _, r := range uaRows(t, "/api/v1/audit", w) {
		if r.ID == ev.ID {
			row = &r
		}
	}
	if row == nil {
		t.Fatalf("the re-fed egress.deny row is not in the audit list: %s", w.Body.String())
	}
	var data map[string]any
	if err := json.Unmarshal(row.Data, &data); err != nil {
		t.Fatal(err)
	}
	if data["path"] != "/a\ufffdb" {
		t.Errorf("row data %s, want the path with U+FFFD for the NUL", row.Data)
	}
	if list, _ := data["sanitized"].([]any); len(list) != 1 || list[0] != "data/path" {
		t.Errorf("row data %s, want sanitized to name data/path", row.Data)
	}
}

// A strict intent row (the change's audit.intent.record) for a request whose path and route parameter hold an encoded
// NUL is stored, and the row lists where: the target, data/path and data/params/id. The cap on the path and the
// parameters cuts a length only and leaves the NUL to the store, so the locations survive to the list.
func TestPG_StrictIntentNULPathKeepsItsLocations(t *testing.T) {
	e := newUnitAuditEnv(t)
	e.srv.cfg.AuditStrict = store.Recorder{Pool: e.pool}
	r := httptest.NewRequest(http.MethodPut, "/api/v1/policies/x", nil)
	r.URL.Path = "/api/v1/policies/p\x00q"
	rctx := chi.NewRouteContext()
	rctx.URLParams.Add("id", "p\x00q")
	rctx.RoutePatterns = []string{"/api/v1/policies/{id}"}
	r = r.WithContext(context.WithValue(r.Context(), chi.RouteCtxKey, rctx))
	if !e.srv.recordStrictIntent(r, rctx, nil) {
		t.Fatal("the strict intent row for a NUL path was refused")
	}
	var target, raw string
	if err := e.pool.QueryRow(context.Background(),
		`SELECT target, data::text FROM audit_events WHERE action = 'audit.intent.record' ORDER BY seq DESC LIMIT 1`).Scan(&target, &raw); err != nil {
		t.Fatal(err)
	}
	var data map[string]any
	if err := json.Unmarshal([]byte(raw), &data); err != nil {
		t.Fatal(err)
	}
	if target != "/api/v1/policies/p�q" || data["path"] != target {
		t.Errorf("target %q path %v, want the NUL replaced", target, data["path"])
	}
	params, _ := data["params"].(map[string]any)
	if params["id"] != "p�q" {
		t.Errorf("params %v, want id with U+FFFD", data["params"])
	}
	list, _ := data["sanitized"].([]any)
	want := map[string]bool{"target": true, "data/path": true, "data/params/id": true}
	for _, p := range list {
		delete(want, p.(string))
	}
	if len(want) != 0 || len(list) != 3 {
		t.Errorf("sanitized = %v, want target, data/path and data/params/id", list)
	}
}
