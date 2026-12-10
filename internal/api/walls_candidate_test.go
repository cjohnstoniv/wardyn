// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/audit"
	"github.com/cjohnstoniv/wardyn/internal/auth/oidc"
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

// foldHosts is the host map's destinations as host:port, in the order the topology serves them.
func foldHosts(f *wallsTopoFold) []string {
	hosts, _ := f.hosts()
	out := make([]string, len(hosts))
	for i, h := range hosts {
		out[i] = fmt.Sprintf("%s:%d", h.Host, h.Port)
	}
	return out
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

// A configuration row is no request and a row not checked counts nowhere, for either caller; a hostless allow
// that was checked still counts, at the unit level only.
func TestWallsCandidateLeavesOutConfigAndUncheckedRows(t *testing.T) {
	for _, security := range []bool{true, false} {
		f, unit, run := candidateFold(security)
		config := candidateRow(run, "sha256:new", egress.CandidateBrokered, 1)
		config.RuleSource = "builtin:upstream-proxy" // the upstream hop's row: a configuration row, never a request
		f.add(config)
		f.add(candidateRow(run, "", "", 1))
		if got := *f.candidateOf(unit, "sha256:new"); got != (WallsUnitCandidate{Revision: "sha256:new"}) {
			t.Errorf("security=%v: counts %+v, want none", security, got)
		}
		// The unchecked row above is an ordinary allow of h.example:443, so the host map holds exactly that host
		// before the hostless row; the hostless row counts at the unit level and adds no host, not even a blank one.
		before := foldHosts(f)
		if len(before) != 1 || before[0] != "h.example:443" {
			t.Fatalf("security=%v: hosts before the hostless row %v, want [h.example:443]", security, before)
		}
		hostless := candidateRow(run, "sha256:new", egress.CandidateListed, 1)
		hostless.Host = ""
		f.add(hostless)
		if got := *f.candidateOf(unit, "sha256:new"); got != (WallsUnitCandidate{Revision: "sha256:new", Listed: 1}) {
			t.Errorf("security=%v: hostless counts %+v, want listed 1", security, got)
		}
		if after := foldHosts(f); !slices.Equal(after, before) {
			t.Errorf("security=%v: hosts %v after the hostless row, want %v", security, after, before)
		}
	}
}

// A broker's allow to Wardyn's own control plane carries the brokered verdict, so the count includes it, while
// its host stays out of the topology.
func TestWallsCandidateCountsControlPlaneBrokered(t *testing.T) {
	for _, security := range []bool{true, false} {
		f, unit, run := candidateFold(security)
		f.add(candidateRow(run, "sha256:new", egress.CandidateListed, 1))
		wd := candidateRow(run, "sha256:new", egress.CandidateWouldDeny, 1)
		wd.Host = "other.example"
		f.add(wd)
		for _, src := range []string{"brokered:recording", "brokered:approvals", "brokered:mint"} {
			cp := candidateRow(run, "sha256:new", egress.CandidateBrokered, 1)
			cp.Host, cp.Port, cp.RuleSource = "wardyn.control.example", 8080, src
			f.add(cp)
		}
		got := *f.candidateOf(unit, "sha256:new")
		if want := (WallsUnitCandidate{Revision: "sha256:new", Listed: 1, WouldDeny: 1, Brokered: 3}); got != want {
			t.Errorf("security=%v: counts %+v, want %+v", security, got, want)
		}
		// Both ordinary hosts reach the host map (the security projection keeps every host; the unit view serves
		// both names), each with count 1 so they order by host. The control-plane host is hidden, so it is absent.
		if got := foldHosts(f); !slices.Equal(got, []string{"h.example:443", "other.example:443"}) {
			t.Errorf("security=%v: hosts %v, want [h.example:443 other.example:443]", security, got)
		}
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

type failingCandidateStore struct{ unsupportedRunStore }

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

// candidateDispatchStore is dispatchTestStore whose run's unit has candidate c, or whose candidate read fails.
type candidateDispatchStore struct {
	*dispatchTestStore
	c   *store.UnitEgressCandidate
	err error
}

func (s *candidateDispatchStore) GetUnitEgressCandidate(context.Context, uuid.UUID) (store.UnitEgressCandidate, error) {
	switch {
	case s.err != nil:
		return store.UnitEgressCandidate{}, s.err
	case s.c == nil:
		return store.UnitEgressCandidate{}, store.ErrNotFound
	}
	return *s.c, nil
}
func (s *candidateDispatchStore) ListUnitEgressCandidates(context.Context) ([]store.UnitEgressCandidate, error) {
	return nil, s.err
}
func (s *candidateDispatchStore) PutUnitEgressCandidate(context.Context, store.UnitEgressCandidate, *types.AuditEvent, store.AuditPrepare) error {
	return nil
}
func (s *candidateDispatchStore) DeleteUnitEgressCandidate(context.Context, uuid.UUID, *types.AuditEvent, store.AuditPrepare) (bool, error) {
	return false, nil
}
func (s *candidateDispatchStore) EgressCandidateSIEM() audit.Sink { return nil }

// Dispatch sends the run's unit's candidate to the proxy and records it on run.policy.resolve; a unit without one
// sends no key; a candidate read error fails the run before any sandbox is created.
func TestDispatchSendsTheUnitsCandidate(t *testing.T) {
	list := []string{"a.example"}
	cand := &store.UnitEgressCandidate{UnitID: store.DefaultUnitID, AllowedDomains: list, Revision: egress.ListRevision(list)}
	for name, tc := range map[string]struct {
		c   *store.UnitEgressCandidate
		err error
	}{"a candidate": {c: cand}, "none": {}, "a read error": {err: errors.New("read failed")}} {
		t.Run(name, func(t *testing.T) {
			rn := &fakeRunner{}
			srv, st, rec, run := dispatchTeardownFixture(t, rn, types.RunPending)
			srv.cfg.Store = &candidateDispatchStore{dispatchTestStore: st, c: tc.c, err: tc.err}
			srv.dispatchRun(context.Background(), run, ceilingForDispatch(governanceCeiling{}, adoEntraUngraded(), bedrockCredUngraded()), dispatchParams{
				RunToken: "run-token", Image: "wardyn/claude-code:latest",
				Policy: types.RunPolicySpec{MinConfinementClass: types.CC1, AllowedDomains: []string{"api.example.com"}},
			})
			rn.mu.Lock()
			spec, creates := rn.lastSpec, rn.createCalls
			rn.mu.Unlock()
			if tc.err != nil {
				got, _ := st.GetRun(context.Background(), run.ID)
				if creates != 0 || got.State != types.RunFailed {
					t.Fatalf("a candidate read error: creates %d, state %s; want no create and FAILED", creates, got.State)
				}
				return
			}
			raw, err := json.Marshal(spec.ProxyConfig)
			if err != nil {
				t.Fatal(err)
			}
			row := findAudit(rec.snapshot(), run.ID, "run.policy.resolve", "success")
			if row == nil {
				t.Fatal("no run.policy.resolve row")
			}
			if tc.c == nil {
				if strings.Contains(string(raw), "egress_candidate") || strings.Contains(string(row.Data), "egress_candidate") {
					t.Errorf("a unit with no candidate sent or recorded egress_candidate: %s", raw)
				}
				return
			}
			if got := spec.ProxyConfig.EgressCandidate; got == nil || got.Revision != cand.Revision || len(got.AllowedDomains) != 1 {
				t.Errorf("proxy config candidate = %+v, want the unit's list and revision", got)
			}
			var data struct {
				EgressCandidate *dispatchEgressCandidate `json:"egress_candidate"`
			}
			if err := json.Unmarshal(row.Data, &data); err != nil || data.EgressCandidate == nil || data.EgressCandidate.Revision != cand.Revision {
				t.Errorf("run.policy.resolve egress_candidate = %+v (%v), want revision %s", data.EgressCandidate, err, cand.Revision)
			}
		})
	}
}

// A candidate read error fails the topology read.
func TestWallsTopologyCandidateReadErrorFails(t *testing.T) {
	h := newHarness(t)
	h.srv.cfg.Store = &wallsTopoStore{} // newHarness wires no store, and the topology reads its units from one
	read := func() (int, bool) {
		w := httptest.NewRecorder()
		r := httptest.NewRequest(http.MethodGet, "/api/v1/walls/topology", nil)
		_, ok := h.srv.wallsTopoUnits(w, r, wallsTopoScope{security: true}, wallsTopoNewFold(true, nil))
		return w.Code, ok
	}
	if code, ok := read(); !ok {
		t.Fatalf("the units read failed before any candidate error: %d", code)
	}
	h.srv.cfg.Store = failingCandidateStore{unsupportedRunStore: unsupportedRunStore{Store: h.srv.cfg.Store}}
	if code, ok := read(); ok || code != http.StatusInternalServerError {
		t.Fatalf("a candidate read error = %d ok %v, want 500 and the read failed", code, ok)
	}
}

// The run's owner reads the candidate fields of their own run: the verdict on an egress.allow row and
// egress_candidate on run.policy.resolve, through GET /audit.
func TestAuditOwnerReadsTheCandidateFields(t *testing.T) {
	run := uuid.New()
	rev := egress.ListRevision([]string{"a.example"})
	st := &auditScopeStore{runs: map[uuid.UUID]types.AgentRun{run: {ID: run, CreatedBy: auditMemberSub}}}
	st.auditByRun = map[uuid.UUID][]types.AuditEvent{run: {
		{ID: uuid.New(), RunID: &run, Action: "egress.allow", Outcome: "success",
			Data: mustJSON(map[string]any{"host": "d.example", "candidate_rev": rev, "candidate_verdict": egress.CandidateWouldDeny})},
		{ID: uuid.New(), RunID: &run, Action: "run.policy.resolve", Outcome: "success",
			Data: mustJSON(map[string]any{"egress_candidate": map[string]any{"unit_id": store.DefaultUnitID, "revision": rev, "allowed_domains": []string{"a.example"}}})},
	}}
	cfg := baseTestConfig(newHarness(t), st)
	cfg.OIDC = &oidc.Authenticator{}
	member := ssoSession(t, auditMemberSub, "member@corp.example", oidc.RoleUser)
	w := doSSO(t, New(cfg), http.MethodGet, "/api/v1/audit?run_id="+run.String(), member, "")
	var rows []types.AuditEvent
	if err := json.Unmarshal(w.Body.Bytes(), &rows); err != nil || len(rows) != 2 {
		t.Fatalf("GET /audit?run_id=: %d %s (%v)", w.Code, w.Body.String(), err)
	}
	for _, ev := range rows {
		var data map[string]any
		if err := json.Unmarshal(ev.Data, &data); err != nil {
			t.Fatal(err)
		}
		switch ev.Action {
		case "egress.allow":
			if data["candidate_rev"] != rev || data["candidate_verdict"] != egress.CandidateWouldDeny {
				t.Errorf("the owner's allow row = %v, want candidate_rev and candidate_verdict", data)
			}
		case "run.policy.resolve":
			if c, ok := data["egress_candidate"].(map[string]any); !ok || c["revision"] != rev {
				t.Errorf("the owner's run.policy.resolve = %v, want egress_candidate with revision %s", data, rev)
			}
		}
	}
}
