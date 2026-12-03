// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package store_test

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

func agentConfigStatusRunIDs(t *testing.T, s store.PG) []uuid.UUID {
	t.Helper()
	runs, err := s.ListAgentConfigStatusRuns(context.Background())
	if err != nil {
		t.Fatalf("ListAgentConfigStatusRuns: %v", err)
	}
	var ids []uuid.UUID
	for _, r := range runs {
		ids = append(ids, r.Run.ID)
	}
	return ids
}

// A second request changes nothing; a read is noted only while requested; a settle is written once, and returns what
// the first request asked for.
func TestRunAgentConfigStatus_RequestOnceSettleOnce_PG(t *testing.T) {
	pool := runsPGPool(t)
	ctx := context.Background()
	s := store.NewPG(pool)
	r := newRun(types.RunRunning)
	r.SandboxRef = "ctr-agent-config"
	run := persistRun(t, ctx, pool, r)

	if _, _, ok, err := s.SettleAgentConfigStatus(ctx, run.ID, store.AgentConfigStateReported, nil); err != nil || ok {
		t.Fatalf("settle with no row: ok %v, err %v; want false, nil", ok, err)
	}
	if err := s.RequestAgentConfigStatus(ctx, run.ID, []string{"/home/agent/drive"}); err != nil {
		t.Fatal(err)
	}
	if err := s.RequestAgentConfigStatus(ctx, run.ID, []string{"/home/agent/drives/other"}); err != nil {
		t.Fatalf("second request: %v", err)
	}
	listed, err := s.ListAgentConfigStatusRuns(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if i := slices.IndexFunc(listed, func(r store.AgentConfigStatusRun) bool { return r.Run.ID == run.ID }); i < 0 ||
		!slices.Equal(listed[i].Requested, []string{"/home/agent/drive"}) {
		t.Fatalf("a requested run is not listed with the first request's paths: %+v", listed)
	}
	if err := s.NoteAgentConfigRead(ctx, run.ID, store.AgentConfigReadMissing); err != nil {
		t.Fatalf("NoteAgentConfigRead: %v", err)
	}
	// An unreachable read keeps the missing one: it says nothing about the file.
	if err := s.NoteAgentConfigRead(ctx, run.ID, store.AgentConfigReadUnreachable); err != nil {
		t.Fatalf("NoteAgentConfigRead: %v", err)
	}
	drives := json.RawMessage(`[{"path":"/home/agent/drive","outcome":"loaded","installed":1,"kept":0,"skipped":0,"failed":0}]`)
	requested, at, ok, err := s.SettleAgentConfigStatus(ctx, run.ID, store.AgentConfigStateReported, drives)
	if err != nil || !ok || !slices.Equal(requested, []string{"/home/agent/drive"}) || at.IsZero() {
		t.Fatalf("first settle: requested %v, ok %v, err %v; want the first request's paths, true", requested, ok, err)
	}
	if _, _, ok, err := s.SettleAgentConfigStatus(ctx, run.ID, store.AgentConfigStateNotReported, nil); err != nil || ok {
		t.Fatalf("second settle: ok %v, err %v; want false, nil", ok, err)
	}
	if err := s.NoteAgentConfigRead(ctx, run.ID, store.AgentConfigReadUnreachable); err != nil {
		t.Fatalf("NoteAgentConfigRead after the settle: %v", err)
	}
	var state, lastRead string
	var got []byte
	if err := pool.QueryRow(ctx, `SELECT state, drives, last_read FROM run_agent_config_status WHERE run_id = $1`, run.ID).Scan(&state, &got, &lastRead); err != nil {
		t.Fatal(err)
	}
	var entries []map[string]any
	if state != store.AgentConfigStateReported || json.Unmarshal(got, &entries) != nil || len(entries) != 1 {
		t.Errorf("row %s %s, want the first settle kept", state, got)
	}
	row, err := s.GetAgentConfigStatus(ctx, run.ID)
	var rowDrives []struct{ Installed int }
	if err != nil || row.State != store.AgentConfigStateReported || !slices.Equal(row.Requested, []string{"/home/agent/drive"}) ||
		row.LastRead != store.AgentConfigReadMissing || json.Unmarshal(row.Drives, &rowDrives) != nil || len(rowDrives) != 1 || rowDrives[0].Installed != 1 {
		t.Errorf("GetAgentConfigStatus: %+v (err %v), want the settled row", row, err)
	}
	if _, err := s.GetAgentConfigStatus(ctx, uuid.New()); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("GetAgentConfigStatus of a run with no row: err %v, want ErrNotFound", err)
	}
	if lastRead != store.AgentConfigReadMissing {
		t.Errorf("last_read %q, want the missing note made while requested, unchanged by the unreachable notes", lastRead)
	}
	if slices.Contains(agentConfigStatusRunIDs(t, s), run.ID) {
		t.Error("a settled run is still listed")
	}
}

// Only a RUNNING run with a sandbox, neither lost nor paused, and a requested row is listed.
func TestRunAgentConfigStatus_ListFilter_PG(t *testing.T) {
	pool := runsPGPool(t)
	ctx := context.Background()
	s := store.NewPG(pool)
	mk := func(state types.RunState, ref string, request bool) types.AgentRun {
		r := newRun(state)
		r.SandboxRef = ref
		run := persistRun(t, ctx, pool, r)
		if request {
			if err := s.RequestAgentConfigStatus(ctx, run.ID, []string{"/home/agent/drive"}); err != nil {
				t.Fatal(err)
			}
		}
		return run
	}
	asked := mk(types.RunRunning, "ctr-asked", true)
	notAsked, noSandbox := mk(types.RunRunning, "ctr-not-asked", false), mk(types.RunRunning, "", true)
	starting, paused, lost := mk(types.RunStarting, "ctr-start", true), mk(types.RunRunning, "ctr-paused", true), mk(types.RunRunning, "ctr-lost", true)
	if _, err := pool.Exec(ctx, `UPDATE agent_runs SET paused_at = now() WHERE id = $1`, paused.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `UPDATE agent_runs SET lost_at = now() WHERE id = $1`, lost.ID); err != nil {
		t.Fatal(err)
	}
	ids := agentConfigStatusRunIDs(t, s)
	if !slices.Contains(ids, asked.ID) {
		t.Errorf("a running run with a requested row is not listed: %v", ids)
	}
	for name, id := range map[string]uuid.UUID{"no row": notAsked.ID, "no sandbox": noSandbox.ID, "starting": starting.ID, "paused": paused.ID, "lost": lost.ID} {
		if slices.Contains(ids, id) {
			t.Errorf("a run with %s is listed", name)
		}
	}
}

// The ended sweep settles only the requested rows of runs that ended (ended_at, or lost as ended), once, with what the
// latest read found.
func TestRunAgentConfigStatus_SettleEnded_PG(t *testing.T) {
	pool := runsPGPool(t)
	ctx := context.Background()
	s := store.NewPG(pool)
	mk := func(state types.RunState) types.AgentRun {
		r := newRun(state)
		r.SandboxRef = "ctr-" + uuid.NewString()[:8]
		run := persistRun(t, ctx, pool, r)
		if err := s.RequestAgentConfigStatus(ctx, run.ID, []string{"/home/agent/drive"}); err != nil {
			t.Fatal(err)
		}
		return run
	}
	live, ended, lostEnded, settled, bare := mk(types.RunRunning), mk(types.RunRunning), mk(types.RunRunning), mk(types.RunRunning), mk(types.RunRunning)
	if _, err := pool.Exec(ctx, `UPDATE agent_runs SET sandbox_ref = '', state = 'COMPLETED', ended_at = now() WHERE id = $1`, bare.ID); err != nil {
		t.Fatal(err)
	}
	if err := s.NoteAgentConfigRead(ctx, ended.ID, store.AgentConfigReadInvalid); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `UPDATE agent_runs SET state = 'COMPLETED', ended_at = now() WHERE id = $1`, ended.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `UPDATE agent_runs SET lost_at = now(), lost_reason = 'ended' WHERE id = $1`, lostEnded.ID); err != nil {
		t.Fatal(err)
	}
	if _, _, ok, err := s.SettleAgentConfigStatus(ctx, settled.ID, store.AgentConfigStateReported, nil); err != nil || !ok {
		t.Fatalf("settle: ok %v, err %v", ok, err)
	}
	if _, err := pool.Exec(ctx, `UPDATE agent_runs SET state = 'COMPLETED', ended_at = now() WHERE id = $1`, settled.ID); err != nil {
		t.Fatal(err)
	}
	mine := func(got []store.EndedAgentConfig) []uuid.UUID {
		var out []uuid.UUID
		for _, e := range got {
			if slices.Contains([]uuid.UUID{live.ID, ended.ID, lostEnded.ID, settled.ID, bare.ID}, e.RunID) {
				if !slices.Equal(e.Requested, []string{"/home/agent/drive"}) {
					t.Errorf("run %s: requested %v", e.RunID, e.Requested)
				}
				wantRead := ""
				if e.RunID == ended.ID {
					wantRead = store.AgentConfigReadInvalid
				}
				if e.LastRead != wantRead {
					t.Errorf("run %s: last read %q, want %q", e.RunID, e.LastRead, wantRead)
				}
				out = append(out, e.RunID)
			}
		}
		slices.SortFunc(out, func(a, b uuid.UUID) int { return slices.Compare(a[:], b[:]) })
		return out
	}
	// A pass settles only the ended runs it read (live is never settled, read or not) and one with no sandbox;
	// an ended run read by no pass settles once it ended longer ago than the bound.
	settle := func(read []uuid.UUID) []uuid.UUID {
		got, err := s.SettleEndedAgentConfigStatus(ctx, read, 30*time.Minute)
		if err != nil {
			t.Fatalf("SettleEndedAgentConfigStatus: %v", err)
		}
		for _, e := range got {
			if e.SettledAt.IsZero() {
				t.Errorf("run %s: no settle time", e.RunID)
			}
		}
		return mine(got)
	}
	if ids := settle([]uuid.UUID{ended.ID, live.ID}); !slices.Equal(ids, agentConfigSortedIDs(ended.ID, bare.ID)) {
		t.Errorf("settled %v, want the ended run read and the one with no sandbox %v", ids, agentConfigSortedIDs(ended.ID, bare.ID))
	}
	if ids := settle(nil); len(ids) != 0 {
		t.Errorf("settled %v with nothing read, want none: the lost run ended just now", ids)
	}
	if _, err := pool.Exec(ctx, `UPDATE agent_runs SET lost_at = now() - interval '31 minutes' WHERE id = $1`, lostEnded.ID); err != nil {
		t.Fatal(err)
	}
	if ids := settle(nil); !slices.Equal(ids, []uuid.UUID{lostEnded.ID}) {
		t.Errorf("settled %v, want the run ended past the bound %v", ids, lostEnded.ID)
	}
	if ids := settle([]uuid.UUID{ended.ID, lostEnded.ID, bare.ID}); len(ids) != 0 {
		t.Errorf("second sweep: %v, want none of these runs", ids)
	}
	if _, _, ok, _ := s.SettleAgentConfigStatus(ctx, live.ID, store.AgentConfigStateNotReported, nil); !ok {
		t.Error("the live run's row was settled by the ended sweep")
	}
}

func TestRunAgentConfigStatus_DeletedWithRun_PG(t *testing.T) {
	pool := runsPGPool(t)
	ctx := context.Background()
	s := store.NewPG(pool)
	run := persistRun(t, ctx, pool, newRun(types.RunRunning))
	if err := s.RequestAgentConfigStatus(ctx, run.ID, []string{"/home/agent/drive"}); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `DELETE FROM agent_runs WHERE id = $1`, run.ID); err != nil {
		t.Fatalf("delete run: %v", err)
	}
	var n int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM run_agent_config_status WHERE run_id = $1`, run.ID).Scan(&n); err != nil || n != 0 {
		t.Errorf("rows after the run was deleted: %d (err %v), want 0", n, err)
	}
}

// An ended run with a requested row is listed for its last read; a settled row is unaudited until marked, listed only
// once older than the age asked for, and never once marked.
func TestRunAgentConfigStatus_EndReadAndAudit_PG(t *testing.T) {
	pool := runsPGPool(t)
	ctx := context.Background()
	s := store.NewPG(pool)
	r := newRun(types.RunRunning)
	r.SandboxRef = "ctr-agent-config-end"
	run := persistRun(t, ctx, pool, r)
	if err := s.RequestAgentConfigStatus(ctx, run.ID, []string{"/home/agent/drive"}); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `UPDATE agent_runs SET state = 'COMPLETED', ended_at = now() WHERE id = $1`, run.ID); err != nil {
		t.Fatal(err)
	}
	ended, err := s.ListEndedAgentConfigStatusRuns(ctx, time.Time{}, uuid.Nil, 1000)
	if err != nil || !slices.ContainsFunc(ended, func(e store.AgentConfigStatusRun) bool { return e.Run.ID == run.ID }) {
		t.Fatalf("ended runs %d, err %v; want the ended run listed", len(ended), err)
	}
	_, at, ok, err := s.SettleAgentConfigStatus(ctx, run.ID, store.AgentConfigStateReported, json.RawMessage(`[]`))
	if err != nil || !ok {
		t.Fatalf("settle: ok %v, err %v", ok, err)
	}
	unaudited := func(age time.Duration) bool {
		rows, err := s.ListUnauditedAgentConfigStatus(ctx, age, 1000)
		if err != nil {
			t.Fatal(err)
		}
		return slices.ContainsFunc(rows, func(u store.UnauditedAgentConfig) bool { return u.RunID == run.ID })
	}
	if unaudited(time.Hour) || !unaudited(0) {
		t.Fatal("a row settled just now: want it unaudited at age 0 and not at an hour")
	}
	// The event is written at the settle's stored time, as a replay: the replay of a row whose mark failed reads the
	// same time back and adds no second row.
	ev := types.AuditEvent{ID: uuid.New(), Time: at.UTC(), ActorType: types.ActorSystem, Actor: "wardynd", Action: "run.agent_config.load", Outcome: "success"}
	first := ev
	if err := store.InsertAuditEvent(store.WithAuditReplay(ctx), pool, &first); err != nil {
		t.Fatal(err)
	}
	rows, err := s.ListUnauditedAgentConfigStatus(ctx, 0, 1000)
	if err != nil {
		t.Fatal(err)
	}
	if i := slices.IndexFunc(rows, func(u store.UnauditedAgentConfig) bool { return u.RunID == run.ID }); i < 0 || !rows[i].SettledAt.Equal(at) {
		t.Fatalf("unaudited row's settle time: want %s listed", at)
	} else {
		replay := ev
		replay.Time = rows[i].SettledAt.UTC()
		if err := store.InsertAuditEvent(store.WithAuditReplay(ctx), pool, &replay); err != nil {
			t.Fatal(err)
		}
	}
	if n := auditRowsWithID(t, pool, ev.ID); n != 1 {
		t.Errorf("the event written and replayed left %d rows, want 1", n)
	}
	if err := s.MarkAgentConfigAudited(ctx, run.ID); err != nil || unaudited(0) {
		t.Errorf("after the mark: err %v, still unaudited %v", err, unaudited(0))
	}
}

func agentConfigSortedIDs(ids ...uuid.UUID) []uuid.UUID {
	slices.SortFunc(ids, func(a, b uuid.UUID) int { return slices.Compare(a[:], b[:]) })
	return ids
}
