// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"encoding/json"
	"net/http"
	"path/filepath"
	"testing"
	"time"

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
