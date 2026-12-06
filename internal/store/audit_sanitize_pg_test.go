// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package store_test

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// nulEvent is an egress.deny whose path, target, actor and a member name hold an encoded NUL, which neither jsonb
// nor text can store.
func nulEvent() types.AuditEvent {
	return types.AuditEvent{ID: uuid.New(), Time: time.Now().UTC(), ActorType: types.ActorSystem, Actor: "proxy\x00",
		Action: "egress.deny", Target: "evil.example/a\x00b", Outcome: "denied", SourceIP: "10.0.0.1",
		Data: json.RawMessage(`{"host":"evil.example","path":"/a\u0000b","k\u0000":"v","big":12345678901234567890123}`)}
}

type storedAudit struct {
	target, actor, sourceIP string
	data                    map[string]any
	raw                     string
}

func readStoredAudit(t *testing.T, pool *pgxpool.Pool, id uuid.UUID) storedAudit {
	t.Helper()
	var s storedAudit
	if err := pool.QueryRow(context.Background(), `SELECT target, actor, source_ip, data::text FROM audit_events WHERE id = $1 ORDER BY seq LIMIT 1`, id).
		Scan(&s.target, &s.actor, &s.sourceIP, &s.raw); err != nil {
		t.Fatalf("read audit row %s: %v", id, err)
	}
	if err := json.Unmarshal([]byte(s.raw), &s.data); err != nil {
		t.Fatalf("stored data is not an object: %s", s.raw)
	}
	return s
}

// wantNULStored checks a stored nulEvent: every NUL became U+FFFD, the large integer kept every digit, the member
// name was replaced, and the row says where it did that.
func wantNULStored(t *testing.T, what string, s storedAudit) {
	t.Helper()
	if s.target != "evil.example/a�b" || s.actor != "proxy�" || s.sourceIP != "10.0.0.1" {
		t.Errorf("%s: target %q actor %q source_ip %q, want the NULs replaced", what, s.target, s.actor, s.sourceIP)
	}
	if s.data["path"] != "/a�b" || s.data["k�"] != "v" || s.data["host"] != "evil.example" {
		t.Errorf("%s: data %s, want path and k replaced and host kept", what, s.raw)
	}
	if !strings.Contains(s.raw, "12345678901234567890123") {
		t.Errorf("%s: data %s lost digits of the large integer", what, s.raw)
	}
	list, _ := s.data["sanitized"].([]any)
	if len(list) != 4 {
		t.Errorf("%s: sanitized = %v, want target, actor, data/path and data/k\\uFFFD", what, s.data["sanitized"])
	}
}

// Every append path stores a row whose path holds a NUL, changes the event in place so the sinks send what the
// store holds, and leaves a chain that verifies.
func TestPG_AuditNUL_EveryAppendPath(t *testing.T) {
	ctx := context.Background()
	pool := runsPGPoolIsolated(t)

	single := nulEvent()
	if err := store.InsertAuditEvent(ctx, pool, &single); err != nil {
		t.Fatalf("single append: %v", err)
	}
	wantNULStored(t, "single", readStoredAudit(t, pool, single.ID))
	if strings.Contains(single.Target, "\x00") || strings.Contains(string(single.Data), `\u0000`) {
		t.Errorf("single: the event still holds a NUL after the write: %q %s", single.Target, single.Data)
	}

	b1, b2 := nulEvent(), nulEvent()
	if _, err := store.InsertAuditEvents(ctx, pool, []*types.AuditEvent{&b1, &b2}); err != nil {
		t.Fatalf("batch append: %v", err)
	}
	wantNULStored(t, "batch 1", readStoredAudit(t, pool, b1.ID))
	wantNULStored(t, "batch 2", readStoredAudit(t, pool, b2.ID))
	if strings.Contains(string(b1.Data), `\u0000`) {
		t.Errorf("batch: the event still holds a NUL after the write: %s", b1.Data)
	}

	rec := []types.AuditEvent{nulEvent()}
	if err := (store.Recorder{Pool: pool}).RecordBatch(ctx, rec); err != nil {
		t.Fatalf("RecordBatch: %v", err)
	}
	wantNULStored(t, "RecordBatch", readStoredAudit(t, pool, rec[0].ID))
	if strings.Contains(string(rec[0].Data), `\u0000`) || strings.Contains(rec[0].Target, "\x00") {
		t.Errorf("RecordBatch: the caller's event still holds a NUL: %q %s", rec[0].Target, rec[0].Data)
	}

	if err := (store.Recorder{Pool: pool}).Record(ctx, nulEvent()); err != nil {
		t.Fatalf("Record: %v", err)
	}

	inTx := nulEvent()
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.InsertAuditEventTx(ctx, tx, &inTx); err != nil {
		_ = tx.Rollback(ctx)
		t.Fatalf("append on a transaction: %v", err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	wantNULStored(t, "InsertAuditEventTx", readStoredAudit(t, pool, inTx.ID))

	verifyChainOK(t, pool)
}

// A row with no NUL is stored as it always was: no sanitized member, the same data.
func TestPG_AuditNUL_PlainRowUntouched(t *testing.T) {
	ctx := context.Background()
	pool := runsPGPoolIsolated(t)
	ev := types.AuditEvent{ID: uuid.New(), Time: time.Now().UTC(), ActorType: types.ActorSystem, Actor: "proxy",
		Action: "egress.deny", Target: "ok.example/x", Outcome: "denied",
		Data: json.RawMessage(`{"path":"/a\\u0000b","n":12345678901234567890123}`)} // a literal backslash and u0000
	before := string(ev.Data)
	if err := store.InsertAuditEvent(ctx, pool, &ev); err != nil {
		t.Fatal(err)
	}
	if string(ev.Data) != before {
		t.Errorf("data %s, want the bytes it came with", ev.Data)
	}
	s := readStoredAudit(t, pool, ev.ID)
	if _, has := s.data["sanitized"]; has || s.data["path"] != `/a\u0000b` {
		t.Errorf("stored %s, want the literal text kept and no sanitized member", s.raw)
	}
}

// A replayed row (the spool's line, written again) lands once with the normalized bytes, and a replay of a row
// with no NUL adds no list.
func TestPG_AuditNUL_ReplayLandsOnce(t *testing.T) {
	ctx := context.Background()
	pool := runsPGPoolIsolated(t)
	ev := nulEvent()
	for range 2 {
		again := ev // the spool re-reads the same original line each time
		if err := store.InsertAuditEvent(store.WithAuditReplay(ctx), pool, &again); err != nil {
			t.Fatal(err)
		}
	}
	if n := auditRowsWithID(t, pool, ev.ID); n != 1 {
		t.Fatalf("%d rows for a replayed NUL row, want 1", n)
	}
	wantNULStored(t, "replay", readStoredAudit(t, pool, ev.ID))

	plain := types.AuditEvent{ID: uuid.New(), Time: time.Now().UTC(), ActorType: types.ActorSystem, Actor: "p",
		Action: "test.replay", Outcome: "success", Data: json.RawMessage(`{"a":1}`)}
	for range 2 {
		again := plain
		if err := store.InsertAuditEvent(store.WithAuditReplay(ctx), pool, &again); err != nil {
			t.Fatal(err)
		}
	}
	if s := readStoredAudit(t, pool, plain.ID); s.raw != `{"a": 1}` {
		t.Errorf("a replay of a row with no NUL stored %s, want it unchanged", s.raw)
	}
}

// A member name that collides once its NUL is replaced keeps both fields, and the list name never overwrites one.
func TestPG_AuditNUL_CollisionsKeepEveryField(t *testing.T) {
	ctx := context.Background()
	pool := runsPGPoolIsolated(t)
	ev := types.AuditEvent{ID: uuid.New(), Time: time.Now().UTC(), ActorType: types.ActorSystem, Actor: "p", Action: "test.collide",
		Outcome: "success", Data: json.RawMessage(`{"a�":1,"a\u0000":2,"sanitized":"mine","_sanitized":"too"}`)}
	if err := store.InsertAuditEvent(ctx, pool, &ev); err != nil {
		t.Fatal(err)
	}
	s := readStoredAudit(t, pool, ev.ID)
	if s.data["a�"] != float64(1) || s.data["a�#2"] != float64(2) || s.data["sanitized"] != "mine" || s.data["_sanitized"] != "too" {
		t.Errorf("stored %s, want every original field kept", s.raw)
	}
	if list, _ := s.data["__sanitized"].([]any); len(list) != 1 || list[0] != "data/a�#2" {
		t.Errorf("stored %s, want the list at __sanitized", s.raw)
	}
}
