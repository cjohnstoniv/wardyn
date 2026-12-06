// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package store_test

import (
	"context"
	"encoding/json"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/cjohnstoniv/wardyn/internal/db"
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

// nulEdgeTarget is a target of exactly MaxAuditTargetLen bytes whose last byte is a NUL: it fits the cap until the NUL
// becomes U+FFFD (three bytes), so the cap must run after the replacement.
func nulEdgeTarget() string { return strings.Repeat("a", store.MaxAuditTargetLen-1) + "\x00" }

// wantCappedEdgeTarget checks what nulEdgeTarget becomes: the cap cut it back to a rune boundary and added the marker,
// so it holds no NUL, no half rune, and no more than the cap plus the marker.
func wantCappedEdgeTarget(t *testing.T, what, got string) {
	t.Helper()
	want := strings.Repeat("a", store.MaxAuditTargetLen-1) + store.AuditTargetTruncatedMarker
	if got != want {
		t.Errorf("%s: target %d bytes ending %q, want the %d a's then the truncation marker", what, len(got), got[max(0, len(got)-20):], store.MaxAuditTargetLen-1)
	}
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

// refuseWhileBusy writes ev with every append slot taken and the chain lock held, checks that the write was refused with
// no row and no hashes, and returns the pool once the holders are done. One refusal per call: a refusal waits out the
// lock bound, which frees the slots it was waiting for.
func refuseWhileBusy(t *testing.T, ev *types.AuditEvent) *pgxpool.Pool {
	t.Helper()
	ctx := context.Background()
	pool := runsPGPoolIsolated(t)
	restore := db.AuditChainLockTimeout
	db.AuditChainLockTimeout = 400 * time.Millisecond
	t.Cleanup(func() { db.AuditChainLockTimeout = restore })
	slots := store.AuditAppendSlotCount(pool)
	holder, poller := outsideConn(t, pool), outsideConn(t, pool)
	release := holdChainLockOn(t, holder)

	var wg sync.WaitGroup
	for range slots {
		wg.Add(1)
		go func() {
			defer wg.Done()
			held := auditProbeEvent()
			_ = store.InsertAuditEvent(ctx, pool, &held) // takes a slot and waits on the held chain lock
		}()
	}
	for deadline := time.Now().Add(3 * time.Second); ; {
		var n int
		if err := poller.QueryRow(ctx, slotWaitersSQL, db.AuditChainLockKey).Scan(&n); err != nil {
			t.Fatal(err)
		}
		if n >= slots {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("only %d of %d slots are taken", n, slots)
		}
		time.Sleep(10 * time.Millisecond)
	}

	err := store.InsertAuditEvent(ctx, pool, ev)
	if !isLockRefusal(err) { // busy, or the lock wait's own bound when a slot freed first: either way the write was refused
		t.Fatalf("write with every slot taken and the chain lock held = %v, want a busy or lock-timeout refusal", err)
	}
	if ev.PrevHash != "" || ev.RowHash != "" {
		t.Errorf("a refused write carries hashes %q %q", ev.PrevHash, ev.RowHash)
	}
	if n := auditRowsWithID(t, pool, ev.ID); n != 0 {
		t.Fatalf("%d rows stored by a refused write, want none", n)
	}
	release()
	wg.Wait()
	return pool
}

// A write refused for a busy append slot has already been normalized: the event the sinks and the spool see is in its
// stored form, with no hashes, and its replay lands once with that form and the list once.
func TestPG_AuditNUL_BusyAdmissionThenReplay(t *testing.T) {
	ev := nulEvent()
	pool := refuseWhileBusy(t, &ev)
	if strings.Contains(ev.Target, "\x00") || strings.Contains(ev.Actor, "\x00") || strings.Contains(string(ev.Data), `\u0000`) {
		t.Errorf("a busy refusal left the event with a NUL: %q %q %s", ev.Target, ev.Actor, ev.Data)
	}
	if err := store.InsertAuditEvent(store.WithAuditReplay(context.Background()), pool, &ev); err != nil { // the spool's replay of the event the sinks saw
		t.Fatalf("replay: %v", err)
	}
	if n := auditRowsWithID(t, pool, ev.ID); n != 1 {
		t.Fatalf("%d rows after the replay, want 1", n)
	}
	wantNULStored(t, "replay after a busy refusal", readStoredAudit(t, pool, ev.ID))
}

// The target cap runs before the slot wait too: a refused write of a target at the cap that ends in a NUL already
// holds the capped target, and its replay stores exactly that.
func TestPG_AuditNUL_BusyAdmissionCapsTheTarget(t *testing.T) {
	ev := nulEvent()
	ev.Target = nulEdgeTarget()
	pool := refuseWhileBusy(t, &ev)
	wantCappedEdgeTarget(t, "busy refusal", ev.Target)
	if err := store.InsertAuditEvent(store.WithAuditReplay(context.Background()), pool, &ev); err != nil {
		t.Fatalf("replay: %v", err)
	}
	wantCappedEdgeTarget(t, "replay after a busy refusal", readStoredAudit(t, pool, ev.ID).target)
}

// The cap is idempotent through a replay: a refused write whose capped target ends at a rune boundary short of the cap
// (a 4-byte rune straddles it) is replayed with that target and stores it unchanged, with one marker.
func TestPG_AuditNUL_ReplayOfACappedTargetKeepsOneMarker(t *testing.T) {
	ctx := context.Background()
	pool := runsPGPoolIsolated(t)
	ev := nulEvent()
	ev.Target = strings.Repeat("a", 506) + "\x00" + "\U0001F600" + "a"
	if err := store.InsertAuditEvent(ctx, pool, &ev); err != nil {
		t.Fatal(err)
	}
	first := ev.Target
	again := ev
	again.ID, again.PrevHash, again.RowHash = uuid.New(), "", ""
	if err := store.InsertAuditEvent(store.WithAuditReplay(ctx), pool, &again); err != nil {
		t.Fatal(err)
	}
	if again.Target != first || strings.Count(again.Target, store.AuditTargetTruncatedMarker) != 1 {
		t.Errorf("a second pass turned %q into %q, want it unchanged with one marker", first[len(first)-20:], again.Target[len(again.Target)-20:])
	}
	if got := readStoredAudit(t, pool, again.ID).target; got != first {
		t.Errorf("stored target %q, want %q", got[len(got)-20:], first[len(first)-20:])
	}
}

// A target at the cap that ends in a NUL is capped after the replacement, on every path that stores it: single,
// batch, Recorder and a caller's transaction. The stored target is what the event holds afterwards.
func TestPG_AuditNUL_TargetCapRunsAfterReplacement(t *testing.T) {
	ctx := context.Background()
	pool := runsPGPoolIsolated(t)
	mk := func() types.AuditEvent {
		ev := nulEvent()
		ev.Target = nulEdgeTarget()
		return ev
	}

	single := mk()
	if err := store.InsertAuditEvent(ctx, pool, &single); err != nil {
		t.Fatal(err)
	}
	wantCappedEdgeTarget(t, "single (event)", single.Target)
	wantCappedEdgeTarget(t, "single (stored)", readStoredAudit(t, pool, single.ID).target)

	b1, b2 := mk(), mk()
	if _, err := store.InsertAuditEvents(ctx, pool, []*types.AuditEvent{&b1, &b2}); err != nil {
		t.Fatal(err)
	}
	wantCappedEdgeTarget(t, "batch (event)", b1.Target)
	wantCappedEdgeTarget(t, "batch (stored)", readStoredAudit(t, pool, b2.ID).target)

	rec := []types.AuditEvent{mk()}
	if err := (store.Recorder{Pool: pool}).RecordBatch(ctx, rec); err != nil {
		t.Fatal(err)
	}
	wantCappedEdgeTarget(t, "RecordBatch (caller's event)", rec[0].Target)
	wantCappedEdgeTarget(t, "RecordBatch (stored)", readStoredAudit(t, pool, rec[0].ID).target)

	inTx := mk()
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.InsertAuditEventTx(ctx, tx, &inTx); err != nil {
		_ = tx.Rollback(ctx)
		t.Fatal(err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	wantCappedEdgeTarget(t, "InsertAuditEventTx (stored)", readStoredAudit(t, pool, inTx.ID).target)
	verifyChainOK(t, pool)
}

// Data that is not one valid JSON value is not rewritten: the insert's own error stands, nothing is stored, and the
// event's data keeps its original bytes.
func TestPG_AuditNUL_TrailingGarbageKeepsTheInsertError(t *testing.T) {
	ctx := context.Background()
	pool := runsPGPoolIsolated(t)
	ev := nulEvent()
	ev.Data = json.RawMessage(`{"path":"/a\u0000b"} trailing`)
	if err := store.InsertAuditEvent(ctx, pool, &ev); err == nil {
		t.Fatal("a row whose data is not one JSON value was stored")
	}
	if string(ev.Data) != `{"path":"/a\u0000b"} trailing` {
		t.Errorf("data %s, want the original bytes", ev.Data)
	}
	if n := auditRowsWithID(t, pool, ev.ID); n != 0 {
		t.Errorf("%d rows stored, want none", n)
	}
}
