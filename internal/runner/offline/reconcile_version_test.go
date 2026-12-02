// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package offline

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/egress"
	"github.com/cjohnstoniv/wardyn/internal/runnerspool"
	"github.com/cjohnstoniv/wardyn/internal/runnerwire"
)

// versionedRun creates a run whose spool holds one record per entry of spans (true: a version-2 record with a span
// id, false: a version-1 record) and whose exit is recorded.
func versionedRun(t *testing.T, m *Manager, org time.Time, id uuid.UUID, spans ...bool) {
	t.Helper()
	createLocalAs(t, m, org, id)
	spool, err := runnerspool.Open(filepath.Join(m.dir, "spools", id.String()), id)
	if err != nil {
		t.Fatal(err)
	}
	for _, span := range spans {
		d := egress.DecisionLog{Request: egress.Request{RunID: id, Host: "example.test", Time: time.Now()}, Decision: egress.Allow}
		if span {
			d.SpanID = "00f067aa0ba902b7"
		}
		if err := spool.Append(t.Context(), d); err != nil {
			t.Fatal(err)
		}
	}
	if err := spool.Close(); err != nil {
		t.Fatal(err)
	}
	m.mu.Lock()
	r := m.state.Runs[id]
	r.Exit = &runnerwire.AgentExit{ExecID: "exec", Code: 0}
	m.state.Runs[id] = r
	m.mu.Unlock()
}

// sentLog is what the organisation acknowledged, per run, in order: "seq <n>" for a spool record, "exit" for the exit.
type sentLog map[uuid.UUID][]string

// send acknowledges every batch, unless drop is set, when it fails the batch as a dropped link would.
func (l sentLog) send(drop *bool) func(context.Context, []runnerwire.Event) error {
	return func(_ context.Context, evs []runnerwire.Event) error {
		if *drop {
			return errors.New("link dropped")
		}
		for _, ev := range evs {
			entry := "exit"
			if ev.Kind == runnerwire.EventSpool {
				var r runnerspool.Record
				if err := json.Unmarshal(ev.Data, &r); err != nil {
					return err
				}
				entry = fmt.Sprint("seq ", r.Seq)
			}
			l[*ev.RunID] = append(l[*ev.RunID], entry)
		}
		return nil
	}
}

var (
	heldRunID  = uuid.MustParse("00000000-0000-4000-8000-000000000001")
	otherRunID = uuid.MustParse("ffffffff-0000-4000-8000-000000000002")
)

// An organisation that stores version 1 gets a run's records up to its first version-2 record and not that run's
// exit; another run replays fully, and the replay before READY succeeds, so the runner comes ready.
func TestReconcile_HoldsAheadForOlderOrg(t *testing.T) {
	m, _, _, org := managerFixture(t)
	versionedRun(t, m, org, heldRunID, false, true, false)
	versionedRun(t, m, org, otherRunID, false, false)
	m.SetOrgSpoolVersion(1)
	sent, drop := sentLog{}, false
	if err := m.replay(t.Context(), sent.send(&drop), false); err != nil {
		t.Fatalf("replay = %v, want nil: a held run does not keep the runner from READY", err)
	}
	if got := sent[heldRunID]; !slices.Equal(got, []string{"seq 1"}) {
		t.Fatalf("held run sent %q, want only seq 1", got)
	}
	if got := sent[otherRunID]; !slices.Equal(got, []string{"seq 1", "seq 2", "exit"}) {
		t.Fatalf("other run sent %q, want its whole backlog and its exit", got)
	}
	if m.state.Runs[heldRunID].ExitAcked {
		t.Fatal("the held run's exit was acknowledged")
	}
}

// Once a connect names version 2, the held records, the ordinary records after them and the exit go, in order.
func TestReconcile_ReplaysAfterUpgrade(t *testing.T) {
	m, _, _, org := managerFixture(t)
	versionedRun(t, m, org, heldRunID, false, true, false)
	versionedRun(t, m, org, otherRunID, false, false)
	m.SetOrgSpoolVersion(1)
	sent, drop := sentLog{}, false
	if err := m.replay(t.Context(), sent.send(&drop), false); err != nil {
		t.Fatal(err)
	}
	m.SetOrgSpoolVersion(2)
	if err := m.replay(t.Context(), sent.send(&drop), true); err != nil {
		t.Fatal(err)
	}
	if got := sent[heldRunID]; !slices.Equal(got, []string{"seq 1", "seq 2", "seq 3", "exit"}) {
		t.Fatalf("held run sent %q, want seq 1-3 then its exit, each once", got)
	}
	if got := sent[otherRunID]; !slices.Equal(got, []string{"seq 1", "seq 2", "exit"}) {
		t.Fatalf("other run sent %q, want it once", got)
	}
}

// A link that drops during a held replay, then reconnects at version 1 and later at version 2, sends nothing twice
// past the cursor and loses nothing.
func TestReconcile_DisconnectMidHold(t *testing.T) {
	m, _, _, org := managerFixture(t)
	versionedRun(t, m, org, heldRunID, false, false, true, false)
	sent, drop := sentLog{}, false
	m.SetOrgSpoolVersion(1)
	if err := m.replay(t.Context(), sent.send(&drop), false); err != nil {
		t.Fatal(err)
	}
	drop = true // the link drops while the run is held, and its replay is tried again
	if err := m.replay(t.Context(), sent.send(&drop), true); err != nil {
		t.Fatalf("a held run sends nothing, so a dropped link changes nothing: %v", err)
	}
	drop = false
	m.SetOrgSpoolVersion(1) // reconnect, still version 1
	if err := m.replay(t.Context(), sent.send(&drop), false); err != nil {
		t.Fatal(err)
	}
	m.SetOrgSpoolVersion(2) // reconnect at version 2; the link drops on the first batch
	drop = true
	if err := m.replay(t.Context(), sent.send(&drop), false); err == nil {
		t.Fatal("a dropped link replayed nothing yet reported success")
	}
	drop = false
	m.SetOrgSpoolVersion(2)
	if err := m.replay(t.Context(), sent.send(&drop), false); err != nil {
		t.Fatal(err)
	}
	if got := sent[heldRunID]; !slices.Equal(got, []string{"seq 1", "seq 2", "seq 3", "seq 4", "exit"}) {
		t.Fatalf("sent %q, want seq 1-4 then the exit, each once", got)
	}
}
