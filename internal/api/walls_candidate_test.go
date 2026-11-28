// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/audit"
	"github.com/cjohnstoniv/wardyn/internal/egress"
	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// candidateRow is an allow row of run, checked against revision rev with the given verdict.
func candidateRow(run uuid.UUID, rev, verdict string, weight int64) store.DecisionRow {
	now := time.Now()
	return store.DecisionRow{ID: uuid.New(), RunID: run, Action: "egress.allow", Host: "h.example", Port: 443,
		RuleSource: egress.RuleSourcePolicyAllowed, Weight: weight, CandidateRev: rev, CandidateVerdict: verdict,
		Time: now, RecordedAt: now, DecidedAt: now}
}

func candidateFold(security bool) (*wallsTopoFold, uuid.UUID, uuid.UUID) {
	unit, run := uuid.New(), uuid.New()
	return wallsTopoNewFold(security, []types.AgentRun{{ID: run, UnitID: &unit}}), unit, run
}

// A unit's counts are those of its current revision: a row checked against an older one is not counted, and a
// security caller's counts are weighted while a unit admin's are one per row.
func TestWallsCandidateCountsTheCurrentRevisionOnly(t *testing.T) {
	for _, security := range []bool{true, false} {
		f, unit, run := candidateFold(security)
		for _, r := range []store.DecisionRow{
			candidateRow(run, "sha256:new", egress.CandidateListed, 5),
			candidateRow(run, "sha256:new", egress.CandidateWouldDeny, 3),
			candidateRow(run, "sha256:new", egress.CandidateBrokered, 2),
			candidateRow(run, "sha256:old", egress.CandidateWouldDeny, 100),
		} {
			f.add(r)
		}
		deny := candidateRow(run, "", "", 1)
		deny.Action = "egress.deny"
		f.add(deny)
		got := *f.candidateOf(unit, "sha256:new")
		want := WallsUnitCandidate{Revision: "sha256:new", Listed: 1, WouldDeny: 1, Brokered: 1}
		if security {
			want = WallsUnitCandidate{Revision: "sha256:new", Listed: 5, WouldDeny: 3, Brokered: 2}
		}
		if got != want {
			t.Errorf("security=%v: counts %+v, want %+v", security, got, want)
		}
	}
}

// A unit admin's count leaves out a hidden row, and a row with no host; a row not checked counts nowhere.
func TestWallsCandidateLeavesOutHiddenAndUncheckedRows(t *testing.T) {
	f, unit, run := candidateFold(false)
	hidden := candidateRow(run, "sha256:new", egress.CandidateBrokered, 1)
	hidden.RuleSource = "builtin:upstream-proxy" // the upstream hop's row: a configuration row, never a request
	hostless := candidateRow(run, "sha256:new", egress.CandidateBrokered, 1)
	hostless.Host = ""
	f.add(hidden)
	f.add(hostless)
	f.add(candidateRow(run, "", "", 1))
	if got := *f.candidateOf(unit, "sha256:new"); got != (WallsUnitCandidate{Revision: "sha256:new"}) {
		t.Errorf("counts %+v, want none", got)
	}
}

// Mixed traffic shows all three counts; all-brokered traffic shows listed 0, would_deny 0 and brokered N, which
// is not "nothing seen".
func TestWallsCandidateAllBrokeredIsNotNothingSeen(t *testing.T) {
	f, unit, run := candidateFold(true)
	for range 4 {
		f.add(candidateRow(run, "sha256:new", egress.CandidateBrokered, 1))
	}
	if got := *f.candidateOf(unit, "sha256:new"); got != (WallsUnitCandidate{Revision: "sha256:new", Brokered: 4}) {
		t.Errorf("all-brokered counts %+v, want brokered 4 and the other two 0", got)
	}
	if got := *f.candidateOf(unit, "sha256:unseen"); got != (WallsUnitCandidate{Revision: "sha256:unseen"}) {
		t.Errorf("a revision no row was checked against = %+v, want zero counts with the revision", got)
	}
}

// The list a PUT stores: trimmed, lower-cased, sorted, with a duplicate and an entry no request matches refused.
func TestNormalizeEgressCandidate(t *testing.T) {
	got, msg := normalizeEgressCandidate([]string{" B.example", "a.example", "*.c.example:8443"})
	if msg != "" || len(got) != 3 || got[0] != "*.c.example:8443" || got[1] != "a.example" || got[2] != "b.example" {
		t.Fatalf("normalize = %v %q", got, msg)
	}
	if got, msg := normalizeEgressCandidate(nil); msg != "" || len(got) != 0 {
		t.Errorf("an empty list = %v %q, want it accepted", got, msg)
	}
	for name, in := range map[string][]string{"a duplicate": {"a.example", "A.example"}, "a mid-label wildcard": {"oidc.*.example.com"}, "a URL": {"https://a.example"}} {
		if _, msg := normalizeEgressCandidate(in); msg == "" {
			t.Errorf("%s was accepted", name)
		}
	}
	over := make([]string, types.MaxAllowedDomainsPerSpec+1)
	for i := range over {
		over[i] = uuid.NewString() + ".example"
	}
	if _, msg := normalizeEgressCandidate(over); msg == "" {
		t.Error("a list over the entry limit was accepted")
	}
}

// A run with no candidate sends no key and records none: the proxy config bytes are today's.
func TestRunEgressCandidateNoneMeansNoKey(t *testing.T) {
	if egressCandidateProxyConfig(nil) != nil || egressCandidateDatum(nil) != nil {
		t.Fatal("no candidate must map to a nil config and a nil datum")
	}
	c := &store.UnitEgressCandidate{UnitID: uuid.New(), AllowedDomains: []string{"a.example"}, Revision: egress.ListRevision([]string{"a.example"})}
	cfg, datum := egressCandidateProxyConfig(c), egressCandidateDatum(c)
	if cfg.Revision != c.Revision || datum.UnitID != c.UnitID || datum.Revision != c.Revision || len(datum.AllowedDomains) != 1 {
		t.Errorf("config %+v datum %+v, want the unit's list and revision", cfg, datum)
	}
	// run.policy.resolve embeds RunPolicySpec: no policy field may use the envelope's key.
	if _, has := any(types.RunPolicySpec{}).(interface{ EgressCandidate() }); has {
		t.Error("RunPolicySpec has an egress candidate member")
	}
}

// A candidate read error fails the dispatch: runEgressCandidate returns it.
func TestRunEgressCandidateReadErrorIsReturned(t *testing.T) {
	s := &Server{cfg: Config{Store: failingCandidateStore{}}}
	if c, err := s.runEgressCandidate(t.Context(), types.AgentRun{}); err == nil || c != nil {
		t.Fatalf("a read error gave %v, %v, want the error", c, err)
	}
}

type failingCandidateStore struct{ store.Store }

func (failingCandidateStore) GetUnitEgressCandidate(context.Context, uuid.UUID) (store.UnitEgressCandidate, error) {
	return store.UnitEgressCandidate{}, errors.New("read failed")
}
func (failingCandidateStore) ListUnitEgressCandidates(context.Context) ([]store.UnitEgressCandidate, error) {
	return nil, errors.New("read failed")
}
func (failingCandidateStore) PutUnitEgressCandidate(context.Context, store.UnitEgressCandidate, *types.AuditEvent, store.AuditPrepare) error {
	return nil
}
func (failingCandidateStore) DeleteUnitEgressCandidate(context.Context, uuid.UUID, *types.AuditEvent, store.AuditPrepare) (bool, error) {
	return false, nil
}
func (failingCandidateStore) EgressCandidateSIEM() audit.Sink { return nil }
