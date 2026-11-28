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
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/audit"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// epochDB is a broker store that lists a fixed set of mints, keeps each claim, and marks what was audited.
type epochDB struct {
	TxBeginner
	mu       sync.Mutex
	minted   []MintedCredential
	claims   map[string]EpochClaim
	recorded map[string]int64 // audited jtis, by the generation holding the claim
	markErr  error            // the next MarkEpochRevoked fails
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

func (d *epochDB) ClaimEpochRevoke(_ context.Context, _ uuid.UUID, gen int64, jti, _, target string) (EpochClaim, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.claims == nil {
		d.claims = map[string]EpochClaim{}
	}
	c, ok := d.claims[jti]
	if !ok {
		c = EpochClaim{EventID: uuid.New(), EventTime: time.Now().UTC().Truncate(time.Microsecond), Gen: gen, Target: target}
		d.claims[jti] = c
	}
	return c, nil
}

func (d *epochDB) MarkEpochRevoked(_ context.Context, _ uuid.UUID, jti string) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if err := d.markErr; err != nil {
		d.markErr = nil
		return err
	}
	d.recorded[jti] = d.claims[jti].Gen
	return nil
}

// epochAudit is an audit store that keeps one row per event id and time, as a replay does, and can refuse or spool.
type epochAudit struct {
	mu     sync.Mutex
	evs    []types.AuditEvent
	calls  int
	answer error // the next Record's answer: a refusal, or audit.ErrSpooled (kept)
}

func (a *epochAudit) Record(_ context.Context, ev types.AuditEvent) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.calls++
	err := a.answer
	a.answer = nil
	if err != nil && !errors.Is(err, audit.ErrSpooled) {
		return err
	}
	for _, have := range a.evs {
		if have.ID == ev.ID && have.Time.Equal(ev.Time) {
			return err
		}
	}
	a.evs = append(a.evs, ev)
	return err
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

// TestRevokeEpoch_AuditRowExactlyOnce: a refused revoke row leaves its credential listed, and the retry writes the
// same event (id and time), so one row lands; a mark that fails after the row was accepted retries the same event,
// which the store does not append again; a spooled row counts as accepted.
func TestRevokeEpoch_AuditRowExactlyOnce(t *testing.T) {
	for _, c := range []struct {
		name      string
		audit     error
		mark      error
		firstFail bool
	}{
		{"audit refused, then retried", errors.New("audit store refused"), nil, true},
		{"mark failed after the row was accepted", nil, errors.New("database down"), true},
		{"audit spooled", audit.ErrSpooled, nil, false},
	} {
		jti := uuid.NewString()
		db := &epochDB{recorded: map[string]int64{}, minted: []MintedCredential{{JTI: jti, Kind: string(types.GrantGitPAT)}}, markErr: c.mark}
		rec := &epochAudit{answer: c.audit}
		b := &Broker{db: db, audit: rec, trustDomain: "wardyn.local"}
		runID := uuid.New()
		got, err := b.RevokeEpoch(context.Background(), runID, 3)
		if c.firstFail != (err != nil) || (c.firstFail && got.Credentials != 0) {
			t.Fatalf("%s: first pass = %+v, %v", c.name, got, err)
		}
		if c.firstFail {
			if _, ok := db.recorded[jti]; ok {
				t.Fatalf("%s: the credential was marked after a failed pass", c.name)
			}
			if got, err = b.RevokeEpoch(context.Background(), runID, 3); err != nil || got.Credentials != 1 {
				t.Fatalf("%s: retry = %+v, %v; want the credential revoked", c.name, got, err)
			}
		}
		if len(rec.evs) != 1 || rec.evs[0].ID != db.claims[jti].EventID || db.recorded[jti] != 3 {
			t.Fatalf("%s: %d rows (calls %d), marked %v; want exactly one row with the claimed id", c.name, len(rec.evs), rec.calls, db.recorded)
		}
	}
}
