// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

// The copy-out door into a kept run, against a real Postgres: the run is a local run on a person's claimed
// Kubernetes runner, marked lost to an outage with the store's own writes.

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/runnerwire"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// keptCopyOutPG is newContainmentEnv with a Kubernetes runner's caps and the run lost to an outage, the loss's
// network cut confirmed as a stop the server saw succeed confirms it.
func keptCopyOutPG(t *testing.T) *containmentEnv {
	t.Helper()
	e := keptCopyOutPGCutPending(t)
	if ok, err := e.pg.ConfirmRunLostCut(context.Background(), e.run.ID, e.lostCut()); err != nil || !ok {
		t.Fatalf("ConfirmRunLostCut: %v %v", ok, err)
	}
	return e
}

// keptCopyOutPGCutPending is keptCopyOutPG with the loss's stop still outstanding: its cut is pending.
func keptCopyOutPGCutPending(t *testing.T) *containmentEnv {
	t.Helper()
	e := newContainmentEnv(t, false)
	seedRunnerCaps(t, e.srv, e.runnerID, runnerwire.Caps{EndsUnkept: true})
	e.markLost()
	return e
}

func (e *containmentEnv) markLost() {
	e.t.Helper()
	if ok, err := e.pg.MarkRunLost(context.Background(), e.run.ID, types.LostOutage, time.Now(), 0); err != nil || !ok {
		e.t.Fatalf("MarkRunLost: %v %v", ok, err)
	}
}

// lostCut is the generation of the pending cut of the run's current loss, read back at its stored lost mark.
func (e *containmentEnv) lostCut() int64 {
	e.t.Helper()
	got, err := e.pg.GetRun(context.Background(), e.run.ID)
	if err != nil || got.LostAt == nil {
		e.t.Fatalf("GetRun: %v %+v", err, got.LostAt)
	}
	gen, err := e.pg.RunLostCut(context.Background(), e.run.ID, *got.LostAt)
	if err != nil || gen <= 0 {
		e.t.Fatalf("RunLostCut = %d %v, want a pending generation", gen, err)
	}
	return gen
}

func (e *containmentEnv) wantMintNotCut(what string) {
	e.t.Helper()
	if code, body := e.mint(e.person); code != http.StatusConflict || !strings.Contains(body, keptCopyOutNotCut) {
		e.t.Fatalf("the owner's mint %s = %d %s, want 409 %q", what, code, body, keptCopyOutNotCut)
	}
	if e.keptCopyOutField(e.person) {
		e.t.Fatalf("kept_copy_out is true %s", what)
	}
}

func TestPG_KeptCopyOut_TheDoorWaitsForTheLossStopToBeConfirmed(t *testing.T) {
	e := keptCopyOutPGCutPending(t)
	// The lost mark is published and the server's stop of the proxy is still outstanding: the owner, a second
	// reader of the run, finds no containment error, no pending report and no stopped agent, and is refused.
	e.wantMintNotCut("while the loss's stop is outstanding")
	if ok, err := e.pg.ConfirmRunLostCut(context.Background(), e.run.ID, e.lostCut()); err != nil || !ok {
		t.Fatalf("ConfirmRunLostCut: %v %v", ok, err)
	}
	if code, body := e.mint(e.person); code != http.StatusOK {
		t.Fatalf("the owner's mint after the stop was confirmed = %d %s, want 200", code, body)
	}
	if !e.keptCopyOutField(e.person) {
		t.Fatal("kept_copy_out is false after the stop was confirmed")
	}
}

func TestPG_KeptCopyOut_AnEarlierLossConfirmationLeavesANewerCutPending(t *testing.T) {
	e := keptCopyOutPGCutPending(t)
	stale := e.lostCut()
	// A revive takes the run back, and the run is lost again before the first loss's stop is confirmed.
	if _, err := e.pool.Exec(context.Background(), `UPDATE agent_runs SET lost_at = NULL, lost_reason = '' WHERE id = $1`, e.run.ID); err != nil {
		t.Fatal(err)
	}
	e.markLost()
	newer := e.lostCut()
	if newer <= stale {
		t.Fatalf("the second loss's generation = %d, want above %d", newer, stale)
	}
	if ok, err := e.pg.ConfirmRunLostCut(context.Background(), e.run.ID, stale); err != nil || ok {
		t.Fatalf("ConfirmRunLostCut(stale) = %v %v, want false", ok, err)
	}
	e.wantMintNotCut("after the earlier loss's stop was confirmed")
	if ok, err := e.pg.ConfirmRunLostCut(context.Background(), e.run.ID, newer); err != nil || !ok {
		t.Fatalf("ConfirmRunLostCut(newer): %v %v", ok, err)
	}
	if code, body := e.mint(e.person); code != http.StatusOK {
		t.Fatalf("the owner's mint after the newer loss's stop was confirmed = %d %s, want 200", code, body)
	}
}

func (e *containmentEnv) mint(c *http.Cookie) (int, string) {
	e.t.Helper()
	w := e.call(c, http.MethodPost, "/api/v1/runs/"+e.run.ID.String()+"/attach-ticket", "")
	return w.Code, w.Body.String()
}

func (e *containmentEnv) keptCopyOutField(c *http.Cookie) bool {
	e.t.Helper()
	w := e.call(c, http.MethodGet, "/api/v1/runs/"+e.run.ID.String(), "")
	if w.Code != http.StatusOK {
		e.t.Fatalf("GET run = %d %s", w.Code, w.Body)
	}
	var out struct {
		KeptCopyOut bool `json:"kept_copy_out"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
		e.t.Fatal(err)
	}
	return out.KeptCopyOut
}

func TestPG_KeptCopyOut_TheOwnerMintsATicketUntilTheAgentStops(t *testing.T) {
	e := keptCopyOutPG(t)
	if code, body := e.mint(e.person); code != http.StatusOK {
		t.Fatalf("the owner's mint = %d %s, want 200", code, body)
	}
	if code, body := e.mint(e.other); code != http.StatusNotFound {
		t.Fatalf("another person's mint = %d %s, want 404", code, body)
	}
	if !e.keptCopyOutField(e.person) {
		t.Fatal("the owner reads kept_copy_out absent, want true")
	}
	got, err := e.pg.GetRun(context.Background(), e.run.ID)
	if err != nil || got.LostAt == nil {
		t.Fatalf("GetRun: %v %+v", err, got.LostAt)
	}
	// PG stores microseconds: the lost mark is read back, never the Go time written.
	if err := e.pg.MarkRunAgentStopped(context.Background(), e.run.ID, *got.LostAt); err != nil {
		t.Fatalf("MarkRunAgentStopped: %v", err)
	}
	code, body := e.mint(e.person)
	if code != http.StatusConflict || !strings.Contains(body, keptCopyOutAgentStopped) {
		t.Fatalf("the owner's mint after the stop = %d %s, want 409 %q", code, body, keptCopyOutAgentStopped)
	}
	if e.keptCopyOutField(e.person) {
		t.Fatal("kept_copy_out is still true after the agent stopped")
	}
}

func TestPG_KeptCopyOut_ContainmentPendingAndTheEndCloseTheDoor(t *testing.T) {
	e := keptCopyOutPG(t)
	e.mustPage(&runnerwire.ContainmentPending{Kind: runner.ContainmentAgentOnly, Since: time.Now().UTC(), Tuple: e.tuple()}, nil)
	code, body := e.mint(e.person)
	if code != http.StatusConflict || !strings.Contains(body, keptCopyOutRemoved) {
		t.Fatalf("the owner's mint with containment pending = %d %s, want 409 %q", code, body, keptCopyOutRemoved)
	}

	e = keptCopyOutPG(t)
	if _, err := e.pool.Exec(context.Background(), `UPDATE agent_runs SET ends_at = now() - interval '1 minute' WHERE id = $1`, e.run.ID); err != nil {
		t.Fatal(err)
	}
	code, body = e.mint(e.person)
	if code != http.StatusConflict || !strings.Contains(body, keptCopyOutPastEnd) {
		t.Fatalf("the owner's mint past the run's end = %d %s, want 409 %q", code, body, keptCopyOutPastEnd)
	}
}

// TestPG_KeptCopyOut_TheLostCutMigrationRunLateLeavesTheDoor: the lost-cut columns reach a database by 0431 or by its
// 0.10 copy 0301, in either order (internal/db's TestPG_LostCutBothUpgradeOrders). The one that runs second runs the
// same file over runs a lost mark already wrote: a pending cut stays pending, so the door stays shut, and a confirmed
// one stays cleared, so the door stays open.
func TestPG_KeptCopyOut_TheLostCutMigrationRunLateLeavesTheDoor(t *testing.T) {
	sql, err := os.ReadFile("../db/migrations/0431_run_lost_cut.sql")
	if err != nil {
		t.Fatal(err)
	}
	pending, confirmed := keptCopyOutPGCutPending(t), keptCopyOutPG(t)
	for _, e := range []*containmentEnv{pending, confirmed} {
		if _, err := e.pool.Exec(context.Background(), string(sql)); err != nil {
			t.Fatalf("run the lost-cut migration again: %v", err)
		}
	}
	pending.wantMintNotCut("after the lost-cut migration ran again")
	if code, body := confirmed.mint(confirmed.person); code != http.StatusOK {
		t.Fatalf("the owner's mint after the lost-cut migration ran again over a confirmed cut = %d %s, want 200", code, body)
	}
	if !confirmed.keptCopyOutField(confirmed.person) {
		t.Fatal("kept_copy_out is false after the lost-cut migration ran again over a confirmed cut")
	}
}
