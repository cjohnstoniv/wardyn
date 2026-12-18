// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

// Postgres-backed test for spooled git transfer records. Guarded by WARDYN_TEST_PG; skipped cleanly when unset.
package store_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/cjohnstoniv/wardyn/internal/egress"
	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// TestRunnerSpoolGitTransferReplay: a spooled git transfer record is one egress.git.transfer row with the request's
// fields, its counts, the spool's own fields and evidence runner_asserted, actor runner:<id>, and its allow row is
// untouched; a git transfer that also carries a call, or that is not an allow, is refused and stores nothing.
func TestRunnerSpoolGitTransferReplay(t *testing.T) {
	pool, st, rn, run, _ := spoolPGFixture(t)
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Microsecond)
	req := egress.Request{RunID: run.ID, Host: "github.com", Port: 443, Method: "POST", Path: "/wardyn/gh/octocat/hello-world/git-upload-pack", Time: now}
	allow := egress.DecisionLog{Request: req, Decision: egress.Allow, RuleSource: "brokered:git", SpanID: spoolSpanID}
	transfer := allow
	transfer.GitTransfer = &egress.GitTransfer{BytesOut: 120, BytesIn: 4096, Ending: egress.GitTransferCut}
	rows := spoolRows(t, run.ID, allow, transfer)
	if rows[1].V != 4 {
		t.Fatalf("the transfer record is version %d, want 4", rows[1].V)
	}
	for _, r := range rows {
		if first, err := st.IngestRunnerDecision(ctx, rn.ID, r, prepareSpoolTest); err != nil || !first {
			t.Fatalf("seq %d = %v %v, want taken", r.Seq, first, err)
		}
	}
	actor, outcome, data := auditRow(t, pool, run.ID, egress.GitTransferAction)
	if actor != "runner:"+rn.ID.String() || outcome != "failure" {
		t.Fatalf("transfer row actor %q outcome %q, want the runner and failure for a cut transfer", actor, outcome)
	}
	for k, want := range map[string]any{"host": "github.com", "port": float64(443), "method": "POST", "path": req.Path, "rule_source": "brokered:git",
		"bytes_out": float64(120), "bytes_in": float64(4096), "ending": egress.GitTransferCut, "span_id": spoolSpanID,
		"evidence_source": string(types.RunEvidenceRunnerAsserted), "spooled": true, "spool_id": rows[1].SpoolID.String(),
		"spool_seq": float64(rows[1].Seq), "spool_hash": rows[1].Hash} {
		if data[k] != want {
			t.Errorf("transfer row %s = %v, want %v", k, data[k], want)
		}
	}
	var n int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM audit_events WHERE run_id=$1 AND action='egress.allow'`, run.ID).Scan(&n); err != nil || n != 1 {
		t.Fatalf("%d allow rows, %v; want the one allow row", n, err)
	}

	mixed := transfer
	mixed.Call = spooledCall(run.ID, now).Call
	denied := transfer
	denied.Decision = egress.Deny
	callEnd := spooledCall(run.ID, now)
	callEnd.GitTransfer = transfer.GitTransfer
	for name, d := range map[string]egress.DecisionLog{"call on an allow": mixed, "deny": denied, "call end": callEnd} {
		row := spoolRows(t, run.ID, d)[0]
		if _, err := st.IngestRunnerDecision(ctx, rn.ID, row, prepareSpoolTest); !errors.Is(err, store.ErrRunnerSpoolRefused) {
			t.Errorf("%s: a git transfer record that is not a plain allow = %v, want ErrRunnerSpoolRefused", name, err)
		}
	}
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM audit_events WHERE run_id=$1 AND action=$2`, run.ID, egress.GitTransferAction).Scan(&n); err != nil || n != 1 {
		t.Fatalf("%d transfer rows, %v; want the one stored", n, err)
	}
}
