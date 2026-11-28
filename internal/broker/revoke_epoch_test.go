// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package broker

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/types"
)

// epochDB is a broker store that lists a fixed set of unrevoked mints and records what is revoked.
type epochDB struct {
	TxBeginner
	mu       sync.Mutex
	minted   []MintedCredential
	recorded map[string]int64
}

func (d *epochDB) UnrevokedMints(context.Context, uuid.UUID) ([]MintedCredential, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	var out []MintedCredential
	for _, mc := range d.minted {
		if _, ok := d.recorded[mc.JTI]; !ok {
			out = append(out, mc)
		}
	}
	return out, nil
}

func (d *epochDB) RecordEpochRevoked(_ context.Context, _ uuid.UUID, gen int64, jti, _, _ string) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if _, ok := d.recorded[jti]; !ok {
		d.recorded[jti] = gen
	}
	return nil
}

type epochAudit struct {
	mu  sync.Mutex
	evs []types.AuditEvent
}

func (a *epochAudit) Record(_ context.Context, ev types.AuditEvent) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.evs = append(a.evs, ev)
	return nil
}

// TestRevokeEpoch_NotesArePauseNotes: each row a stopped pause writes carries its own per-kind note, scope run_pause
// and the generation, never revokeNote's denylist sentence; a jti is revoked at one pause only.
func TestRevokeEpoch_NotesArePauseNotes(t *testing.T) {
	kinds := []string{string(types.GrantGitHubToken), string(types.GrantGitPAT), string(types.GrantSSHKey), string(types.GrantAPIKey), "gcp_token", ""}
	db := &epochDB{recorded: map[string]int64{}}
	for _, k := range kinds {
		db.minted = append(db.minted, MintedCredential{JTI: uuid.NewString(), Kind: k})
	}
	rec := &epochAudit{}
	b := &Broker{db: db, audit: rec, trustDomain: "wardyn.local"}
	runID := uuid.New()
	got, err := b.RevokeEpoch(context.Background(), runID, 11)
	if err != nil || got.Credentials != len(kinds) || got.GitHubQueued != 0 {
		t.Fatalf("RevokeEpoch = %+v, %v; want %d credentials", got, err, len(kinds))
	}
	if len(rec.evs) != len(kinds) {
		t.Fatalf("%d audit rows; want %d", len(rec.evs), len(kinds))
	}
	for _, ev := range rec.evs {
		var d map[string]any
		if err := json.Unmarshal(ev.Data, &d); err != nil {
			t.Fatal(err)
		}
		note, _ := d["note"].(string)
		if ev.Action != "credential.revoke" || ev.Actor != "wardyn-broker" || d["scope"] != "run_pause" || d["pause_gen"] != float64(11) ||
			note != epochRevokeNote(d["kind"].(string)) || !strings.HasPrefix(note, epochNoteLead) || strings.Contains(note, "denylist") {
			t.Fatalf("row %s %s %v; want a run_pause revoke with its pause note", ev.Action, ev.Actor, d)
		}
		if ev.Target != spiffeForRun("wardyn.local", runID) {
			t.Fatalf("row target %q; want the run's SPIFFE ID", ev.Target)
		}
	}
	for _, k := range kinds {
		if strings.Contains(epochRevokeNote(k), "denylist") {
			t.Fatalf("epochRevokeNote(%q) relies on the identity denylist", k)
		}
	}
	if again, err := b.RevokeEpoch(context.Background(), runID, 12); err != nil || again.Credentials != 0 {
		t.Fatalf("the next pause's RevokeEpoch = %+v, %v; want nothing left to revoke", again, err)
	}
}

// TestRevokeEpoch_UnsupportedStore: a store without the epoch listing refuses rather than revoking nothing.
func TestRevokeEpoch_UnsupportedStore(t *testing.T) {
	b := &Broker{audit: &epochAudit{}}
	if _, err := b.RevokeEpoch(context.Background(), uuid.New(), 1); !errors.Is(err, errEpochRevokeUnsupported) {
		t.Fatalf("RevokeEpoch on a store without the listing = %v; want errEpochRevokeUnsupported", err)
	}
}
