// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package offline

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/runnerwire"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// legacyAgentExit is AgentExit as an organisation from before AgentExit.Reason decodes it: every field it knows,
// and no other accepted (runner_exits.go reads an agent_exit event with DisallowUnknownFields).
type legacyAgentExit struct {
	Generation uuid.UUID `json:"generation"`
	ExecID     string    `json:"exec_id"`
	Ref        string    `json:"ref"`
	Code       int       `json:"code"`
	ObservedAt time.Time `json:"observed_at"`
}

func decodeLegacyExit(t *testing.T, ev runnerwire.Event) legacyAgentExit {
	t.Helper()
	var exit legacyAgentExit
	dec := json.NewDecoder(bytes.NewReader(ev.Data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&exit); err != nil {
		t.Fatalf("an older organisation refuses the agent_exit event %s: %v", ev.Data, err)
	}
	return exit
}

// failedExit stores a failed exit with a reason on a new run and returns the run.
func failedExit(t *testing.T, m *Manager, org time.Time) uuid.UUID {
	t.Helper()
	id := createLocal(t, m, org)
	m.mu.Lock()
	defer m.mu.Unlock()
	r := m.state.Runs[id]
	r.Exit = &runnerwire.AgentExit{Generation: uuid.New(), ExecID: "exec", Ref: "runner:r/" + id.String(), Code: 137, ObservedAt: time.Now().UTC().Truncate(time.Second), Reason: types.ExitOOMKilled}
	m.state.Runs[id] = r
	return id
}

// A failed exit stored with a reason reaches an organisation that does not read one without it, on every delivery:
// the first lost on the link, the second accepted. The stored receipt keeps its reason, so the same runner sends it
// to the organisation once that is upgraded.
func TestReplayedExitDropsItsReasonForAnOrganisationThatReadsNone(t *testing.T) {
	m, _, _, org := managerFixture(t)
	ctx := context.Background()
	id := failedExit(t, m, org)
	m.SetOrgExitReason(false) // the AUTH_OK of an older organisation says nothing

	var sent []runnerwire.Event
	lose := errors.New("link lost before the ack")
	attempt := func(fail bool) error {
		return m.replayRun(ctx, id, func(_ context.Context, evs []runnerwire.Event) error {
			for _, ev := range evs {
				if ev.Kind == runnerwire.EventAgentExit {
					sent = append(sent, ev)
				}
			}
			if fail {
				return lose
			}
			return nil
		})
	}
	if err := attempt(true); !errors.Is(err, lose) {
		t.Fatalf("first delivery = %v, want the lost link", err)
	}
	if err := attempt(false); err != nil {
		t.Fatalf("second delivery: %v", err)
	}
	if len(sent) != 2 {
		t.Fatalf("exit sent %d times, want 2", len(sent))
	}
	for i, ev := range sent {
		if got := decodeLegacyExit(t, ev); got.Code != 137 {
			t.Errorf("delivery %d carried code %d, want 137", i+1, got.Code)
		}
	}
	m.mu.Lock()
	stored := m.state.Runs[id].Exit
	acked := m.state.Runs[id].ExitAcked
	m.mu.Unlock()
	if stored == nil || stored.Reason != types.ExitOOMKilled || !acked {
		t.Fatalf("stored receipt = %+v acked %v, want its reason kept and the exit acked", stored, acked)
	}

	// The organisation is upgraded: an exit that has not been delivered yet goes with its reason.
	m.SetOrgExitReason(true)
	next := failedExit(t, m, org)
	sent = nil
	if err := m.replayRun(ctx, next, func(_ context.Context, evs []runnerwire.Event) error {
		sent = append(sent, evs...)
		return nil
	}); err != nil {
		t.Fatalf("delivery after the upgrade: %v", err)
	}
	var exits []runnerwire.AgentExit
	for _, ev := range sent {
		if ev.Kind != runnerwire.EventAgentExit {
			continue
		}
		var exit runnerwire.AgentExit
		if err := json.Unmarshal(ev.Data, &exit); err != nil {
			t.Fatal(err)
		}
		exits = append(exits, exit)
	}
	if len(exits) != 1 || exits[0].Reason != types.ExitOOMKilled || exits[0].Code != 137 {
		t.Fatalf("exits after the upgrade = %+v, want one with code 137 and reason oom_killed", exits)
	}
}

// The peer decides each delivery, not the one that was current when the exit was stored or first sent: an exit sent
// with its reason to an organisation that then rolls back goes again without it.
func TestReplayedExitFollowsTheCurrentOrganisationAfterARollback(t *testing.T) {
	m, _, _, org := managerFixture(t)
	ctx := context.Background()
	id := failedExit(t, m, org)

	m.SetOrgExitReason(true)
	var first, second runnerwire.Event
	lose := errors.New("link lost before the ack")
	capture := func(into *runnerwire.Event, err error) func(context.Context, []runnerwire.Event) error {
		return func(_ context.Context, evs []runnerwire.Event) error {
			for _, ev := range evs {
				if ev.Kind == runnerwire.EventAgentExit {
					*into = ev
				}
			}
			return err
		}
	}
	if err := m.replayRun(ctx, id, capture(&first, lose)); !errors.Is(err, lose) {
		t.Fatalf("first delivery = %v, want the lost link", err)
	}
	m.SetOrgExitReason(false) // the organisation was rolled back
	if err := m.replayRun(ctx, id, capture(&second, nil)); err != nil {
		t.Fatalf("second delivery: %v", err)
	}
	var withReason runnerwire.AgentExit
	if err := json.Unmarshal(first.Data, &withReason); err != nil || withReason.Reason != types.ExitOOMKilled {
		t.Fatalf("delivery to the new organisation = %s (%v), want its reason", first.Data, err)
	}
	if got := decodeLegacyExit(t, second); got.Code != 137 {
		t.Errorf("delivery to the older organisation carried code %d, want 137", got.Code)
	}
}
