// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

// A person's pause against store.PG. Guarded by WARDYN_TEST_PG: skipped cleanly when unset, must PASS when set.

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/broker"
	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// pgStopRunner is pauseRunner that can end a sandbox and exec the flush into an interactive idle.
type pgStopRunner struct {
	*pauseRunner
	ends int
}

func (r *pgStopRunner) EndSandbox(context.Context, string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.ends++
	return nil
}

func (r *pgStopRunner) ExecStream(_ context.Context, _ string, spec runner.ExecSpec) (*runner.ExecSession, error) {
	out := flushedMark + "\n"
	if spec.Argv[0] == "cat" {
		out = "bash\x00/usr/local/bin/agent-run\x00--idle\x00"
	}
	return &runner.ExecSession{Stdout: strings.NewReader(out), Wait: func() (int, error) { return 0, nil }}, nil
}

// pgEpochBroker is the harness's broker with the epoch revoke the production broker has; it minted nothing, so it
// revokes nothing. A stopped pause refuses its Resume on a broker without the method.
type pgEpochBroker struct{ *fakeBroker }

func (pgEpochBroker) RevokeEpoch(context.Context, uuid.UUID, int64) (broker.EpochRevoke, error) {
	return broker.EpochRevoke{}, nil
}

// pgAuditRows is the server's audit rows of action for run id.
func pgAuditRows(srv *Server, id uuid.UUID, action string) []types.AuditEvent {
	var out []types.AuditEvent
	for _, ev := range srv.cfg.Audit.(*recRecorder).snapshot() {
		if ev.Action == action && ev.RunID != nil && *ev.RunID == id {
			out = append(out, ev)
		}
	}
	return out
}

// TestPG_PausePerson_RoundTrip: a person's freeze and stop are marked, audited and resumed through store.PG.
func TestPG_PausePerson_RoundTrip(t *testing.T) {
	rn := &pgStopRunner{pauseRunner: &pauseRunner{fakeRunner: &fakeRunner{}, freeze: map[types.ConfinementClass]bool{types.CC1: true}}}
	srv, pool := pgHarnessWithRunner(t, rn)
	srv.cfg.Broker = pgEpochBroker{srv.cfg.Broker.(*fakeBroker)}
	pg := store.NewPG(pool)
	ctx := context.Background()
	run := newFinalizeRun()
	run.SandboxRef, run.Interactive = "ref-pause-"+run.ID.String(), true
	created, err := pg.CreateRun(ctx, run)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `UPDATE agent_runs SET state='RUNNING', sandbox_ref=$2 WHERE id=$1`, created.ID, run.SandboxRef); err != nil {
		t.Fatal(err)
	}
	path := "/api/v1/runs/" + created.ID.String()

	// The freeze: marked manual, audited, resumed by Resume alone.
	if w := do(t, srv, http.MethodPost, path+"/pause", adminToken, ""); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"method":"freeze"`) {
		t.Fatalf("pause = %d %s, want 200 freeze", w.Code, w.Body.String())
	}
	if got, _ := pg.GetRun(ctx, created.ID); got.PausedReason != types.PauseManual {
		t.Fatalf("after the freeze: %q, want manual", got.PausedReason)
	}
	if rows := pgAuditRows(srv, created.ID, "run.pause"); len(rows) != 1 {
		t.Fatalf("run.pause rows = %d, want 1", len(rows))
	}
	if w := do(t, srv, http.MethodPost, path+"/resume", adminToken, ""); w.Code != http.StatusOK {
		t.Fatalf("resume = %d %s, want 200", w.Code, w.Body.String())
	}
	if got, _ := pg.GetRun(ctx, created.ID); got.PausedAt != nil {
		t.Fatalf("after resume: paused at %v", got.PausedAt)
	}

	// The stop: marked stopped with its start owed, its sandbox ended, audited; then claimed, started and cleared.
	cur, _ := pg.GetRun(ctx, created.ID)
	if _, err := srv.pauseStop(ctx, cur, types.ActorSystem, "wardynd", string(types.PauseManual)); err != nil {
		t.Fatalf("pauseStop: %v", err)
	}
	stopped, _ := pg.GetRun(ctx, created.ID)
	owed, _ := pg.RunAgentStartOwedAt(ctx, created.ID)
	if stopped.PausedReason != types.PauseStopped || owed == nil || rn.ends != 1 {
		t.Fatalf("after the stop: %q owed %v ends %d, want stopped, owed, one end", stopped.PausedReason, owed, rn.ends)
	}
	lctx, unlock, err := srv.lockRunOp(ctx, created.ID)
	if err != nil {
		t.Fatal(err)
	}
	claimed, resumeAt, _, done, err := srv.claimStoppedResume(lctx, pg, created.ID, types.ActorSystem, "wardynd")
	unlock()
	if err != nil || done || claimed.PausedReason != types.PauseResuming || !resumeAt.After(*stopped.PausedAt) {
		t.Fatalf("claim = %q %v done %v err %v, want resuming after the stop", claimed.PausedReason, resumeAt, done, err)
	}
	if err := pg.ClearRunAgentStartOwed(ctx, created.ID, 0, *owed); err != nil { // the revive's start landed
		t.Fatal(err)
	}
	if paused, err := srv.clearResumed(ctx, pg, created.ID, resumeAt, types.ActorSystem, "wardynd"); err != nil || paused {
		t.Fatalf("clearResumed = %v, %v; want cleared", paused, err)
	}
	if got, _ := pg.GetRun(ctx, created.ID); got.PausedAt != nil || got.LostAt != nil {
		t.Fatalf("after the stopped resume: paused %v lost %v", got.PausedAt, got.LostAt)
	}
	if rows := pgAuditRows(srv, created.ID, "run.resume"); len(rows) != 2 {
		t.Fatalf("run.resume rows = %d, want 2", len(rows))
	}
}
