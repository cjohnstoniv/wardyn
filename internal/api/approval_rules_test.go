// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// TestApprovalRuleDraftDryRunWritesNothing (C3): the draft dry run runs each matching PENDING approval through the
// dry-run decide path and writes no row of any kind: no would-approve, no skip, no authz.denied from a gate. A row
// on an ended run is reported as run_ended without entering decide(), whose run-ended refusal cancels the run's
// approvals: that cancel would move the row and write approval.cancel through the approval store.
func TestApprovalRuleDraftDryRunWritesNothing(t *testing.T) {
	t.Setenv(envApprovalRules, approvalRulesOn)
	f := newRuleFix(t, func(f *ruleFix) { f.st.enf = map[string]bool{capEgressHost: true} })
	ended := f.run
	ended.ID, ended.State = uuid.New(), types.RunCompleted
	f.st.runs[ended.ID] = ended
	seedOn := func(runID uuid.UUID, kind types.ApprovalKind, scope string) uuid.UUID {
		ap, err := f.aps.Request(context.Background(), types.ApprovalRequest{ID: uuid.New(), RunID: runID, Kind: kind, RequestedScope: json.RawMessage(scope)})
		if err != nil {
			t.Fatal(err)
		}
		return ap.ID
	}
	seed := func(kind types.ApprovalKind, scope string) uuid.UUID { return seedOn(f.run.ID, kind, scope) }
	tool, host := seed(types.ApprovalToolCall, ruleToolScope), seed(types.ApprovalEgressDomain, ruleEgressScope)
	late := seedOn(ended.ID, types.ApprovalToolCall, ruleToolScope) // a row the run's end did not cancel
	// The approval store's own writes (ruleApprovals.CancelForRun's approval.cancel, through fsmStore.Record) land
	// in the same recorder as recordAudit's, so this count covers the store as well as the audit path.
	before := len(f.h.audit.snapshot())
	w := do(t, f.srv, http.MethodPost, "/api/v1/governance/approval-rules/dry-run", adminToken, approvalRuleBody)
	if w.Code != http.StatusOK {
		t.Fatalf("dry run = %d %s", w.Code, w.Body)
	}
	if after := f.h.audit.snapshot(); len(after) != before {
		t.Fatalf("the draft dry run wrote %d audit rows: %+v", len(after)-before, after[before:])
	}
	var rep approvalRuleReport
	if err := json.Unmarshal(w.Body.Bytes(), &rep); err != nil {
		t.Fatal(err)
	}
	outcomes := map[uuid.UUID]string{}
	for _, row := range rep.Pending {
		outcomes[row.ApprovalID] = row.Outcome + "/" + row.Reason
	}
	if outcomes[tool] != "would_approve/" || outcomes[host] != "skip/capability_egress_host" ||
		outcomes[late] != "skip/"+reasonApprovalRunEnded || len(outcomes) != 3 {
		t.Fatalf("report outcomes = %v; want the tool call would_approve, the host skipped and the ended run's row run_ended", outcomes)
	}
	for _, id := range []uuid.UUID{tool, host, late} {
		f.pending(id)
	}
}

// TestApprovalRuleDraftDryRunRunEndingInDecide: a run that ends after the draft dry run's match, on decide()'s own
// read, answers run_ended, and the report-only decide cancels nothing: the row stays PENDING, no approval.cancel.
func TestApprovalRuleDraftDryRunRunEndingInDecide(t *testing.T) {
	t.Setenv(envApprovalRules, approvalRulesOn)
	f := newRuleFix(t, func(f *ruleFix) { f.st.endInDecide = true })
	ap, err := f.aps.Request(context.Background(), types.ApprovalRequest{ID: uuid.New(), RunID: f.run.ID, Kind: types.ApprovalToolCall, RequestedScope: json.RawMessage(ruleToolScope)})
	if err != nil {
		t.Fatal(err)
	}
	before := len(f.h.audit.snapshot()) // recordAudit and the approval store's approval.cancel both land here
	w := do(t, f.srv, http.MethodPost, "/api/v1/governance/approval-rules/dry-run", adminToken, approvalRuleBody)
	var rep approvalRuleReport
	if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &rep) != nil {
		t.Fatalf("dry run = %d %s", w.Code, w.Body)
	}
	if after := f.h.audit.snapshot(); len(after) != before {
		t.Fatalf("the draft dry run wrote %d audit rows: %+v", len(after)-before, after[before:])
	}
	if len(rep.Pending) != 1 || rep.Pending[0].Outcome+"/"+rep.Pending[0].Reason != "skip/"+reasonApprovalRunEnded {
		t.Fatalf("report = %+v; want the row skipped as %s", rep.Pending, reasonApprovalRunEnded)
	}
	f.pending(ap.ID)
}

// TestApprovalRuleListAnswersTheSwitch: the list route answers the rules and the switch as requests read it.
func TestApprovalRuleListAnswersTheSwitch(t *testing.T) {
	t.Setenv(envApprovalRules, approvalRulesDryRun)
	f := newRuleFix(t)
	w := do(t, f.srv, http.MethodGet, "/api/v1/governance/approval-rules", adminToken, "")
	var body struct {
		Rules  []types.ApprovalRule `json:"approval_rules"`
		Switch string               `json:"switch"`
	}
	if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &body) != nil || len(body.Rules) != 1 || body.Switch != approvalRulesDryRun {
		t.Fatalf("list = %d %s", w.Code, w.Body)
	}
}

// TestApprovalRuleDryRunSelectsStoredRuleOnlyByName: a body holding the name key and nothing else previews the saved
// rule; every other body is a draft and is validated as one, so an edited draft with kinds omitted or emptied is
// refused rather than answered with the saved rule's report.
func TestApprovalRuleDryRunSelectsStoredRuleOnlyByName(t *testing.T) {
	t.Setenv(envApprovalRules, approvalRulesOn)
	f := newRuleFix(t)
	const path = "/api/v1/governance/approval-rules/dry-run"
	w := do(t, f.srv, http.MethodPost, path, adminToken, `{"name":"ci-review"}`)
	var rep approvalRuleReport
	if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &rep) != nil || rep.Rule.Name != "ci-review" ||
		rep.Rule.Mode != types.ApprovalRuleEnforce || len(rep.Rule.Kinds) != 2 {
		t.Fatalf("a name-only body = %d %s; want the saved rule", w.Code, w.Body)
	}
	if w := do(t, f.srv, http.MethodPost, path, adminToken, `{"name":"missing"}`); w.Code != http.StatusNotFound {
		t.Fatalf("a name-only body for an absent rule = %d %s; want 404", w.Code, w.Body)
	}
	for name, body := range map[string]string{
		"edited draft, kinds omitted": `{"name":"ci-review","mode":"dry_run","match":{"repos":["narrow/repo"]}}`,
		"edited draft, kinds empty":   `{"name":"ci-review","kinds":[],"match":{"repos":["narrow/repo"]}}`,
		"name and empty kinds only":   `{"name":"ci-review","kinds":[]}`,
		"name and mode only":          `{"name":"ci-review","mode":"enforce"}`,
	} {
		w := do(t, f.srv, http.MethodPost, path, adminToken, body)
		if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "kinds is required") {
			t.Errorf("%s = %d %s; want 400 kinds is required", name, w.Code, w.Body)
		}
	}
}

// TestApprovalRuleDryRunHonoursTheWaitBudget: a pending row at or past its expiry, which the sweep has not yet
// moved, is skipped as already decided, as Decide's conditional update would refuse it; one still ahead of it, or
// with no expiry, would be approved. The clock is the server's, which a store with no database clock stands in for.
func TestApprovalRuleDryRunHonoursTheWaitBudget(t *testing.T) {
	t.Setenv(envApprovalRules, approvalRulesOn)
	now := time.Unix(1_800_000_000, 0).UTC()
	at := func(d time.Duration) *time.Time { return new(now.Add(d)) }
	for _, c := range []struct {
		name    string
		expires *time.Time
		want    string
	}{
		{"expired a minute ago", at(-time.Minute), "skip/" + reasonApprovalAlreadyDecided},
		{"expires at this instant", at(0), "skip/" + reasonApprovalAlreadyDecided},
		{"expires a minute ahead", at(time.Minute), "would_approve/"},
		{"no expiry", nil, "would_approve/"},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newRuleFix(t)
			f.srv.cfg.Now = func() time.Time { return now }
			ap, err := f.aps.Request(context.Background(), types.ApprovalRequest{ID: uuid.New(), RunID: f.run.ID, Kind: types.ApprovalToolCall,
				RequestedScope: json.RawMessage(ruleToolScope), ExpiresAt: c.expires})
			if err != nil {
				t.Fatal(err)
			}
			w := do(t, f.srv, http.MethodPost, "/api/v1/governance/approval-rules/dry-run", adminToken, approvalRuleBody)
			var rep approvalRuleReport
			if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &rep) != nil || len(rep.Pending) != 1 {
				t.Fatalf("dry run = %d %s", w.Code, w.Body)
			}
			if got := rep.Pending[0].Outcome + "/" + rep.Pending[0].Reason; got != c.want || rep.Pending[0].ApprovalID != ap.ID {
				t.Fatalf("outcome = %s; want %s", got, c.want)
			}
		})
	}
}

// pagedRuleStore serves the approval feed newest first from rows, and after each read a new request lands at its
// head, as one raised during the dry run would. Every other Pager read panics (nil).
type pagedRuleStore struct {
	*ruleStore
	store.Pager
	rows   []types.ApprovalRequest
	reads  []store.Page
	states []types.ApprovalState
}

func (s *pagedRuleStore) ListApprovalsPage(_ context.Context, state types.ApprovalState, p store.Page) ([]types.ApprovalRequest, error) {
	s.reads = append(s.reads, p)
	s.states = append(s.states, state)
	rows := s.rows
	if state != "" { // a read of one state is not the feed the look back reads once
		rows = slices.DeleteFunc(slices.Clone(rows), func(r types.ApprovalRequest) bool { return r.State != state })
		return rows[:min(p.Limit, len(rows))], nil
	}
	head := rows[0]
	head.ID, head.RequestedAt = uuid.New(), head.RequestedAt.Add(time.Second)
	s.rows = append([]types.ApprovalRequest{head}, rows...)
	end := len(rows)
	if p.Limit > 0 {
		end = min(p.Offset+p.Limit, len(rows))
	}
	if p.Offset >= end {
		return []types.ApprovalRequest{}, nil
	}
	return rows[p.Offset:end], nil
}

// TestApprovalRuleDryRunReadsTheRecentFeedOnce: the 7-day look back reads the feed in one bounded read, so a request
// raised during the scan neither repeats a row nor hides one. Read by OFFSET pages, the row that landed at the head
// pushed the last row of a page onto the next page too.
func TestApprovalRuleDryRunReadsTheRecentFeedOnce(t *testing.T) {
	t.Setenv(envApprovalRules, approvalRulesOn)
	f := newRuleFix(t)
	ps := &pagedRuleStore{ruleStore: f.st}
	now := time.Now()
	for i := range 300 {
		ps.rows = append(ps.rows, types.ApprovalRequest{ID: uuid.New(), RunID: f.run.ID, Kind: types.ApprovalToolCall, State: types.ApprovalApproved,
			RequestedScope: json.RawMessage(ruleToolScope), RequestedAt: now.Add(-time.Duration(i+1) * time.Minute)})
	}
	f.srv.cfg.Store = ps
	w := do(t, f.srv, http.MethodPost, "/api/v1/governance/approval-rules/dry-run", adminToken, approvalRuleBody)
	var rep approvalRuleReport
	if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &rep) != nil {
		t.Fatalf("dry run = %d %s", w.Code, w.Body)
	}
	seen := map[uuid.UUID]bool{}
	for _, r := range rep.Recent {
		if seen[r.ApprovalID] {
			t.Fatalf("approval %s reported twice", r.ApprovalID)
		}
		seen[r.ApprovalID] = true
	}
	// The first read is the PENDING one; the recent look back is the one after it.
	if len(rep.Recent) != 300 || rep.RecentTruncated || len(ps.reads) != 2 || ps.reads[1].Limit != approvalRuleHistoryScan+1 || ps.reads[1].Since.IsZero() {
		t.Fatalf("recent = %d rows (truncated %v) over reads %+v; want 300 in one read of %d rows that carries a Since", len(rep.Recent), rep.RecentTruncated, ps.reads, approvalRuleHistoryScan+1)
	}
}

// TestApprovalRuleDryRunBoundsThePendingRead: the PENDING half of the report is one bounded read of the newest rows and
// says so when more are left.
func TestApprovalRuleDryRunBoundsThePendingRead(t *testing.T) {
	t.Setenv(envApprovalRules, approvalRulesOn)
	f := newRuleFix(t)
	ps := &pagedRuleStore{ruleStore: f.st}
	now := time.Now()
	for i := range approvalRulePendingScan + 5 {
		ps.rows = append(ps.rows, types.ApprovalRequest{ID: uuid.New(), RunID: f.run.ID, Kind: types.ApprovalToolCall, State: types.ApprovalPending,
			RequestedScope: json.RawMessage(ruleToolScope), RequestedAt: now.Add(-time.Duration(i+1) * time.Minute)})
	}
	f.srv.cfg.Store = ps
	w := do(t, f.srv, http.MethodPost, "/api/v1/governance/approval-rules/dry-run", adminToken, approvalRuleBody)
	var rep approvalRuleReport
	if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &rep) != nil {
		t.Fatalf("dry run = %d %s", w.Code, w.Body)
	}
	if len(rep.Pending) != approvalRulePendingScan || !rep.PendingTruncated || len(ps.reads) == 0 ||
		ps.states[0] != types.ApprovalPending || ps.reads[0].Limit != approvalRulePendingScan+1 {
		t.Fatalf("pending = %d rows (truncated %v) over reads %+v states %v; want %d rows, truncated, one read of %d PENDING rows",
			len(rep.Pending), rep.PendingTruncated, ps.reads, ps.states, approvalRulePendingScan, approvalRulePendingScan+1)
	}
}

// TestApprovalRuleDryRunStopsWhenTheCallerIsGone: a cancelled request reads no further rows and answers the
// cancellation.
func TestApprovalRuleDryRunStopsWhenTheCallerIsGone(t *testing.T) {
	f := newRuleFix(t)
	for range 3 {
		if _, err := f.aps.Request(context.Background(), types.ApprovalRequest{ID: uuid.New(), RunID: f.run.ID, Kind: types.ApprovalToolCall,
			RequestedScope: json.RawMessage(ruleToolScope)}); err != nil {
			t.Fatal(err)
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	rep, err := f.srv.approvalRuleDryRun(ctx, testApprovalRule())
	if !errors.Is(err, context.Canceled) || len(rep.Pending) != 0 {
		t.Fatalf("dry run on a cancelled context = %d rows, err %v; want no rows and context.Canceled", len(rep.Pending), err)
	}
}

// doneProbeApprovals cancels the dry run's caller at the first read a rule's decide makes, and reports whether that
// read's context then ends.
type doneProbeApprovals struct {
	ApprovalService
	cancel func()
	ended  chan bool
	once   sync.Once
}

func (p *doneProbeApprovals) Get(ctx context.Context, id uuid.UUID) (types.ApprovalRequest, error) {
	if _, isPolicy := policyDeciderFrom(ctx); isPolicy {
		p.once.Do(func() {
			p.cancel()
			select {
			case <-ctx.Done():
				p.ended <- true
			case <-time.After(5 * time.Second):
				p.ended <- false
			}
		})
	}
	return p.ApprovalService.Get(ctx, id)
}

// TestApprovalRuleDryRunDecideEndsWithTheCaller: the decide a dry run makes for a matched row reads on the caller's
// lifetime, so a caller that goes away mid-row ends that decide's reads too.
func TestApprovalRuleDryRunDecideEndsWithTheCaller(t *testing.T) {
	f := newRuleFix(t)
	if _, err := f.aps.Request(context.Background(), types.ApprovalRequest{ID: uuid.New(), RunID: f.run.ID, Kind: types.ApprovalToolCall,
		RequestedScope: json.RawMessage(ruleToolScope)}); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	probe := &doneProbeApprovals{ApprovalService: f.aps, cancel: cancel, ended: make(chan bool, 1)}
	f.srv.cfg.Approvals = probe
	_, _ = f.srv.approvalRuleDryRun(ctx, testApprovalRule())
	select {
	case ended := <-probe.ended:
		if !ended {
			t.Fatal("the rule's decide read on after the dry run's caller went away")
		}
	default:
		t.Fatal("the dry run made no decide read")
	}
}

// TestApprovalRuleDryRunNamesTheStoredRuleThatTakesTheRow: a drafted rule over a row a stored enforce rule already
// approves reports that stored rule as the one that takes it live; a stored rule of the draft's own name is the draft's.
func TestApprovalRuleDryRunNamesTheStoredRuleThatTakesTheRow(t *testing.T) {
	t.Setenv(envApprovalRules, approvalRulesOn)
	f := newRuleFix(t) // stored enforce rule "ci-review" matches tool calls on org/repo
	ap, err := f.aps.Request(context.Background(), types.ApprovalRequest{ID: uuid.New(), RunID: f.run.ID, Kind: types.ApprovalToolCall,
		RequestedScope: json.RawMessage(ruleToolScope)})
	if err != nil {
		t.Fatal(err)
	}
	const path = "/api/v1/governance/approval-rules/dry-run"
	taken := func(body string) string {
		t.Helper()
		w := do(t, f.srv, http.MethodPost, path, adminToken, body)
		var rep approvalRuleReport
		if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &rep) != nil || len(rep.Pending) != 1 || rep.Pending[0].ApprovalID != ap.ID {
			t.Fatalf("dry run of %s = %d %s", body, w.Code, w.Body)
		}
		return rep.Pending[0].TakenBy
	}
	if got := taken(approvalRuleBody); got != "ci-review" { // the draft is named "draft"
		t.Errorf("taken_by of a drafted rule = %q, want ci-review", got)
	}
	if got := taken(`{"name":"ci-review"}`); got != "" { // the stored rule itself: no other rule takes it
		t.Errorf("taken_by of the stored rule's own dry run = %q, want empty", got)
	}
}

// TestApprovalRuleBaseNamesTheStoredRule: what a held edit compares is the stored rule's identity and version as well
// as its text, so a rule removed and created again with the same text, or edited by another write, is another target.
// An absent rule (a create) stays distinct from every stored one.
func TestApprovalRuleBaseNamesTheStoredRule(t *testing.T) {
	rule := testApprovalRule()
	same := rule
	replaced, bumped := rule, rule
	replaced.ID = uuid.New()
	bumped.Version++
	hash := func(r types.ApprovalRule, found bool) string { return computeETag(approvalRuleBaseOf(r, found)) }
	if hash(rule, true) != hash(same, true) {
		t.Error("an unchanged rule hashes differently from itself")
	}
	if hash(rule, true) == hash(replaced, true) {
		t.Error("a rule replaced by another id with the same text hashes the same")
	}
	if hash(rule, true) == hash(bumped, true) {
		t.Error("a rule at another version hashes the same")
	}
	if hash(rule, true) == hash(types.ApprovalRule{}, false) {
		t.Error("an absent rule hashes like a stored one")
	}
}

// racedPutStore answers a put as if another writer had committed since the handler's read: the stored rule moved to
// version 5 and this put replaced version 4.
type racedPutStore struct{ *ruleStore }

func (racedPutStore) PutApprovalRule(_ context.Context, w types.ApprovalRuleWrite, _ string) (types.ApprovalRule, error) {
	return types.ApprovalRule{ID: uuid.New(), Name: w.Name, Version: 5, Mode: w.Mode, ApprovalRuleSpec: w.ApprovalRuleSpec}, nil
}

// TestApprovalRulePutAuditNamesTheVersionItReplaced: was_version is the revision the write replaced, which the saved
// row says, not the one the handler read before another writer committed.
func TestApprovalRulePutAuditNamesTheVersionItReplaced(t *testing.T) {
	f := newRuleFix(t, func(f *ruleFix) { f.st.rules[0].Version = 3 })
	f.srv.cfg.Store = racedPutStore{f.st}
	w := do(t, f.srv, http.MethodPut, "/api/v1/governance/approval-rules/ci-review", adminToken, approvalRuleBody)
	if w.Code != http.StatusOK {
		t.Fatalf("put = %d %s", w.Code, w.Body)
	}
	for _, ev := range f.h.audit.snapshot() {
		if ev.Action != approvalRuleWriteAction {
			continue
		}
		var data struct {
			Version    int `json:"version"`
			WasVersion int `json:"was_version"`
		}
		if json.Unmarshal(ev.Data, &data) != nil || data.Version != 5 || data.WasVersion != 4 {
			t.Fatalf("audit data %s; want version 5, was_version 4", ev.Data)
		}
		return
	}
	t.Fatal("the put wrote no governance.approval_rule.write row")
}

// TestValidateApprovalRuleTrimsPresetNames: a preset name saved with surrounding space is stored trimmed, as a repo
// is, so the rule matches the run's preset instead of being accepted and never matching.
func TestValidateApprovalRuleTrimsPresetNames(t *testing.T) {
	w := types.ApprovalRuleWrite{Name: "ci", ApprovalRuleSpec: types.ApprovalRuleSpec{
		Kinds:   []types.ApprovalKind{types.ApprovalEgressDomain},
		Match:   types.ApprovalRuleMatch{Presets: []types.ApprovalRulePreset{{Name: " ci-build ", Version: 3}}},
		Approve: types.ApprovalRuleApprove{Hosts: []string{"pkg.example.com"}, EgressScope: types.ScopeRun}}}
	if err := validateApprovalRule(&w); err != nil {
		t.Fatalf("validate: %v", err)
	}
	if want := (types.ApprovalRulePreset{Name: "ci-build", Version: 3}); !slices.Equal(w.Match.Presets, []types.ApprovalRulePreset{want}) {
		t.Errorf("presets = %+v, want %+v", w.Match.Presets, want)
	}
}
