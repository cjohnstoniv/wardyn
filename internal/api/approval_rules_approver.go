// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/adoscope"
	"github.com/cjohnstoniv/wardyn/internal/authz"
	"github.com/cjohnstoniv/wardyn/internal/ghscope"
	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// Policy as approver: an approval rule (approval_rules.go) approves a fresh tool_call or egress_domain row a
// service identity's run raises, by calling decide() as its own principal, policy:<rule_id>. Every gate a person's
// decision meets binds unchanged; this file only adds who the decider is and what it may reach.

// envApprovalRules switches the approver: off (default, unset), dry_run (every rule acts as dry_run) or on. Env-only,
// like the four-eyes switches: a switch that widens reach needs deploy access, not a console click.
const envApprovalRules = "WARDYN_APPROVAL_RULES"

const (
	approvalRulesOff    = "off"
	approvalRulesDryRun = "dry_run"
	approvalRulesOn     = "on"
)

// approvalRulesActor is the actor of a skip row written before any rule matched.
const approvalRulesActor = "wardyn/approval-rules"

// raiseRulesWait is how long a raise's answer waits for its rules: well under the 5 seconds the proxy waits for the
// raise. The answer never carries the decision, so the wait only spares the proxy's first poll a miss.
const raiseRulesWait = time.Second

// raiseAnswerBy is how long after a raise arrived its answer may still wait for its rules, whatever the raise itself
// took: a second short of the proxy's 5, for the answer's way back. A var only so a test need not wait it out.
var raiseAnswerBy = 4 * time.Second

// approvalRulesBound bounds reading and matching the rules with the dry runs, and then again the live rule's turn. A
// rule it cuts off leaves the row to a person. A var only so a test need not wait it out.
var approvalRulesBound = 3 * time.Second

// policyDecisionBound bounds a rule's decision once every gate has passed. approvalRulesBound stops a rule before that
// write and never inside it, where a cut could leave a decided row reported as undecided.
const policyDecisionBound = 10 * time.Second

// validateApprovalRulesSwitch is the boot check (ValidateEnvToggles): exactly off, dry_run or on, or unset.
func validateApprovalRulesSwitch() error {
	switch v := os.Getenv(envApprovalRules); v {
	case "", approvalRulesOff, approvalRulesDryRun, approvalRulesOn:
		return nil
	default:
		return fmt.Errorf("invalid %s=%q: want off, dry_run or on", envApprovalRules, v)
	}
}

// approvalRulesSwitch is the switch as a request reads it. Boot refused any other value, so one read here as off.
func approvalRulesSwitch() string {
	if validateApprovalRulesSwitch() != nil || os.Getenv(envApprovalRules) == "" {
		return approvalRulesOff
	}
	return os.Getenv(envApprovalRules)
}

// policyDecidableKinds is the positive allow-list of kinds a rule may decide. A kind added to types.ApprovalKinds
// later is never decidable until it is listed here.
var policyDecidableKinds = map[types.ApprovalKind]bool{
	types.ApprovalToolCall:     true,
	types.ApprovalEgressDomain: true,
}

// policyDecider is the decider on a policy context: the rule as matched, and whether this decide stops at the
// dry-run line. report is the draft dry run (POST /governance/approval-rules/dry-run), which writes no row at all.
type policyDecider struct {
	rule   types.ApprovalRule
	m      types.ApprovalPolicyMatch
	dryRun bool
	report bool
	// writing is set once the decision's write began, on a bound of its own (decisionContext).
	writing bool
}

type policyDeciderKey struct{}

func withPolicyDecider(ctx context.Context, d *policyDecider) context.Context {
	return context.WithValue(ctx, policyDeciderKey{}, d)
}

func policyDeciderFrom(ctx context.Context) (*policyDecider, bool) {
	d, ok := ctx.Value(policyDeciderKey{}).(*policyDecider)
	return d, ok && d != nil
}

// policyMatchFrom is the match an approval.decide row carries, nil for any other decider.
func policyMatchFrom(ctx context.Context) *types.ApprovalPolicyMatch {
	if d, ok := policyDeciderFrom(ctx); ok {
		m := d.m
		return &m
	}
	return nil
}

// policyActor is the principal a rule decides as. The id is the rule's UUID, so a rename keeps the actor.
func policyActor(d *policyDecider) string { return "policy:" + d.m.RuleID.String() }

// startApprovalRules is the raise hook: it runs the rules on work of their own that a shutdown waits for, and returns
// when they are done, after raiseRulesWait, or raiseAnswerBy after the raise arrived (ctx), whichever is first. The
// raise's answer is the row as created either way; the proxy and toolgate see the decision when they poll its id.
func (s *Server) startApprovalRules(ctx context.Context, created types.ApprovalRequest) {
	wait := raiseRulesWait
	if arrived, ok := ctx.Value(raiseArrivalKey{}).(time.Time); ok {
		wait = min(wait, raiseAnswerBy-time.Since(arrived)) // below zero is no wait
	}
	done := make(chan struct{})
	s.goBackground(func() {
		defer close(done)
		defer func() {
			if p := recover(); p != nil {
				slog.Error("wardynd: PANIC in an approval's rules (contained)", slog.String("approval_id", created.ID.String()), slog.Any("panic", p))
			}
		}()
		s.runApprovalRules(created)
	})
	select {
	case <-done:
	case <-time.After(wait):
	}
}

// raiseArrivalKey carries when an internal request, a raise among them, arrived: before its token was checked.
type raiseArrivalKey struct{}

func stampRaiseArrival(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), raiseArrivalKey{}, time.Now())))
	})
}

// runApprovalRules runs the rules on a fresh row. Only a row this raise created reaches it (never a dedup or a
// rejoin), and only with the switch on: off reads no rule at all. The live rule is matched first, and the dry runs
// share approvalRulesBound with that; the live rule's turn then gets an approvalRulesBound of its own, so nothing a
// staged rule does spends it. A rule cut off leaves the row pending for a person. A decision already past its gates
// gets policyDecisionBound instead.
func (s *Server) runApprovalRules(created types.ApprovalRequest) {
	sw := approvalRulesSwitch()
	// One MCP call returns here too, before any rule is read: its tool rule asks for a person.
	if sw == approvalRulesOff || !policyDecidableKinds[created.Kind] || created.GrantID != nil || isExactCallRow(created) {
		return
	}
	rs, ok := s.cfg.Store.(store.ApprovalRuleStore)
	if !ok {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), approvalRulesBound)
	defer cancel()
	// The dry runs end earlier, so a live rule's turn comes sooner.
	dryCtx, cancelDry := context.WithTimeout(ctx, approvalRulesBound*2/3)
	defer cancelDry()
	// The skip rows are written once every rule had its turn, the live rule's (the last) first; they share one second.
	var skips []func(context.Context)
	defer func() {
		rowCtx, cancelRows := context.WithTimeout(context.Background(), time.Second)
		defer cancelRows()
		for _, write := range slices.Backward(skips) {
			write(rowCtx)
		}
	}()
	skip := func(ctx context.Context, d *policyDecider, reason string) {
		if ctx.Err() != nil && (d == nil || !d.writing) { // a write that began has its own bound, and its own answer
			reason = reasonApprovalRuleTimedOut
		}
		skips = append(skips, func(rowCtx context.Context) { s.recordPolicySkip(rowCtx, created, d, reason) })
	}
	run, err := s.cfg.Store.GetRun(ctx, created.RunID)
	if err != nil {
		skip(ctx, nil, "run_unreadable")
		return
	}
	if !isServicePrincipal(run.CreatedBy) {
		return
	}
	rules, err := rs.ListApprovalRules(ctx)
	if err != nil {
		skip(ctx, nil, "rules_unreadable")
		return
	}
	turn := func(ctx context.Context, d *policyDecider) {
		if ctx.Err() != nil {
			skip(ctx, d, reasonApprovalRuleTimedOut)
		} else if code, reason := s.policyDecide(ctx, created.ID, d); code != http.StatusOK {
			skip(ctx, d, reason)
		}
	}
	// The first matching enforce rule by name decides, so staging a rule never changes what a live one decides. An
	// enforce rule that cannot be matched leaves the row to a person: a later one must not decide in its place.
	staged := func(rule types.ApprovalRule) bool {
		return sw == approvalRulesDryRun || rule.Mode != types.ApprovalRuleEnforce
	}
	var live *policyDecider
	for _, rule := range rules {
		if live != nil || staged(rule) {
			continue
		}
		m, ok, err := s.matchApprovalRule(ctx, rule, created, run)
		if err != nil {
			skip(ctx, nil, "run_policy_unreadable")
			return
		}
		if ok {
			live = &policyDecider{rule: rule, m: m}
		}
	}
	// Every matching dry_run rule reports, before the decision: after it they would meet a decided row. One that
	// cannot be matched stops no other rule, and all of them read the same policy, so one row says it.
	unread := false
	for _, rule := range rules {
		if !staged(rule) {
			continue
		}
		m, ok, err := s.matchApprovalRule(dryCtx, rule, created, run)
		if err != nil && !unread {
			unread = true
			skip(dryCtx, nil, "run_policy_unreadable")
		}
		if ok {
			turn(dryCtx, &policyDecider{rule: rule, m: m, dryRun: true})
		}
	}
	if live != nil {
		liveCtx, cancelLive := context.WithTimeout(context.Background(), approvalRulesBound)
		defer cancelLive()
		turn(liveCtx, live)
	}
}

// policyDecide calls decide() as the rule, on a fresh context that carries no sidecar or human identity, and
// returns the status and wire reason it answered. The fresh context ends when ctx does, so a dry run whose caller
// went away stops its reads; it takes none of ctx's values.
func (s *Server) policyDecide(ctx context.Context, id uuid.UUID, d *policyDecider) (int, string) {
	var scope types.ApprovalScope // decide takes a scope on an egress_domain approval only
	if _, isHost := d.m.Matched["host"]; isHost {
		scope = d.rule.Approve.EgressScope
	}
	body := mustJSON(map[string]any{
		"decision_scope": scope,
		"reason":         fmt.Sprintf("approval rule %s v%d", d.rule.Name, d.rule.Version),
	})
	rctx := chi.NewRouteContext()
	rctx.URLParams.Add("id", id.String())
	base, cancel := context.WithCancel(context.Background())
	defer cancel()
	defer context.AfterFunc(ctx, cancel)()
	dctx := context.WithValue(withPolicyDecider(base, d), chi.RouteCtxKey, rctx)
	req, err := http.NewRequestWithContext(dctx, http.MethodPost, "/api/v1/approvals/"+id.String()+"/approve", bytes.NewReader(body))
	if err != nil {
		return http.StatusInternalServerError, "request_build_failed"
	}
	sink := &policySink{header: http.Header{}}
	s.decide(sink, req, true)
	return sink.status(), sink.reason()
}

// policySink is the ResponseWriter decide() answers the approver on: it keeps the status and the wire reason.
type policySink struct {
	header http.Header
	code   int
	body   bytes.Buffer
}

func (p *policySink) Header() http.Header { return p.header }

func (p *policySink) WriteHeader(code int) {
	if p.code == 0 {
		p.code = code
	}
}

func (p *policySink) Write(b []byte) (int, error) {
	p.WriteHeader(http.StatusOK)
	if p.body.Len() > maxDecisionBody {
		return len(b), nil
	}
	return p.body.Write(b)
}

func (p *policySink) status() int {
	if p.code == 0 {
		return http.StatusOK
	}
	return p.code
}

func (p *policySink) reason() string {
	var e struct {
		Reason string `json:"reason"`
	}
	if json.Unmarshal(p.body.Bytes(), &e) != nil || e.Reason == "" {
		return fmt.Sprintf("status_%d", p.status())
	}
	return e.Reason
}

// recordPolicySkip writes approval.policy.skip: a rule matched (d) or the hook could not tell (d nil), and the row
// stays PENDING for a person.
func (s *Server) recordPolicySkip(ctx context.Context, ap types.ApprovalRequest, d *policyDecider, reason string) {
	actor, data := approvalRulesActor, map[string]any{"approval_id": ap.ID, "kind": ap.Kind, "reason": reason}
	if d != nil {
		actor, data["policy"] = policyActor(d), d.m
	}
	s.recordAudit(withPolicyReport(ctx, d), s.auditEvent(&ap.RunID, types.ActorSystem, actor, "approval.policy.skip", ap.ID.String(), "failure", mustJSON(data)))
}

// withPolicyReport keeps a draft dry run's context on a row written outside decide(), so recordAudit drops it too.
func withPolicyReport(ctx context.Context, d *policyDecider) context.Context {
	if d != nil && d.report {
		return withPolicyDecider(ctx, d)
	}
	return ctx
}

// policyDryRunStop is decide()'s one-way line for a dry-run decider: the gates above it all ran, nothing below it
// runs. It writes approval.policy.would_approve and answers 200 without deciding. An enforcing rule stops here only
// when its time ran out in the gates.
func (s *Server) policyDryRunStop(w http.ResponseWriter, r *http.Request, ap types.ApprovalRequest, scope types.ApprovalScope) bool {
	d, ok := policyDeciderFrom(r.Context())
	if !ok {
		return false
	}
	if !d.dryRun {
		if r.Context().Err() == nil {
			return false
		}
		writeErrorReason(w, http.StatusServiceUnavailable, reasonApprovalRuleTimedOut, "the approval rule ran out of time")
		return true
	}
	// Decide's conditional update refuses a row at or past its expiry, by the database's clock; so does this.
	now, err := s.dbNow(r.Context())
	if err != nil {
		writeServerError(w, r, "read the database's clock", err)
		return true
	}
	if ap.ExpiresAt != nil && !now.Before(*ap.ExpiresAt) {
		writeErrorReason(w, http.StatusConflict, reasonApprovalAlreadyDecided, "approval already decided")
		return true
	}
	// A row already known to be policy-stale would meet the store's fence and be refused when the rule enforces, so
	// it is not a would-approve. This answers the refusal's reason and closes nothing: a dry run writes no row.
	if ap.PolicyChanged {
		writeErrorReason(w, http.StatusConflict, reasonApprovalPolicyChanged, approvalPolicyDryRunBody)
		return true
	}
	s.recordAudit(r.Context(), s.auditEvent(&ap.RunID, types.ActorSystem, policyActor(d), "approval.policy.would_approve", ap.ID.String(), "success",
		mustJSON(map[string]any{"approval_id": ap.ID, "kind": ap.Kind, "decision_scope": scope, "policy": d.m})))
	writeJSON(w, http.StatusOK, map[string]bool{"would_approve": true})
	return true
}

// decisionContext is the context decide() works on from its decision's write on: the request's, except that a rule's,
// once past the one-way line, is no longer cut by its turn's bound but by policyDecisionBound.
func decisionContext(ctx context.Context) (context.Context, context.CancelFunc) {
	d, ok := policyDeciderFrom(ctx)
	if !ok {
		return ctx, func() {}
	}
	d.writing = true
	return context.WithTimeout(context.WithoutCancel(ctx), policyDecisionBound)
}

// authorizePolicyDecision is authorizeUserDecision's arm for a rule: the kind allow-list, never an Azure DevOps
// escalation (any tool_call with a grant id) or one MCP call (isMCPCallRow), a service identity's run, the rule re-read at the version it matched,
// its predicates re-run, then the reach bound of the kind. It loads both rows.
func (s *Server) authorizePolicyDecision(w http.ResponseWriter, r *http.Request, id uuid.UUID, d *policyDecider) (types.ApprovalRequest, types.AgentRun, bool, bool) {
	ctx := r.Context()
	var run types.AgentRun
	ap, err := s.cfg.Approvals.Get(ctx, id)
	if err != nil {
		writeErrorReason(w, http.StatusNotFound, reasonApprovalNotFound, "approval not found")
		return ap, run, false, false
	}
	if !policyDecidableKinds[ap.Kind] || ap.GrantID != nil || isExactCallRow(ap) { // the belt to runApprovalRules' return
		writeErrorReason(w, http.StatusForbidden, reasonApprovalRuleNotApplicable, "an approval rule never decides this approval")
		return ap, run, false, false
	}
	if run, err = s.cfg.Store.GetRun(ctx, ap.RunID); err != nil {
		writeServerError(w, r, "get run", err)
		return ap, run, false, false
	}
	if !isServicePrincipal(run.CreatedBy) {
		writeErrorReason(w, http.StatusForbidden, reasonApprovalRuleNotApplicable, "an approval rule decides only a service identity's runs")
		return ap, run, false, false
	}
	cur, err := s.rereadApprovalRule(ctx, d)
	switch {
	case errors.Is(err, store.ErrNotFound):
		writeErrorReason(w, http.StatusNotFound, reasonApprovalRuleNotFound, "approval rule not found")
		return ap, run, false, false
	case err != nil:
		writeServerError(w, r, "read approval rule", err)
		return ap, run, false, false
	case cur.ID != d.m.RuleID || cur.Version != d.m.RuleVersion:
		writeErrorReason(w, http.StatusConflict, reasonApprovalRuleChanged, "the approval rule changed after it matched")
		return ap, run, false, false
	}
	if _, matched, err := s.matchApprovalRule(ctx, cur, ap, run); err != nil {
		writeServerError(w, r, "match approval rule", err)
		return ap, run, false, false
	} else if !matched {
		writeErrorReason(w, http.StatusForbidden, reasonApprovalRuleNotApplicable, "the approval rule no longer matches this approval")
		return ap, run, false, false
	}
	if ap.Kind == types.ApprovalEgressDomain {
		host := approvalHost(ap)
		denied, exceptionEnds, err := s.personDeniedHost(ctx, ap.RunID, host, mcpSandboxKeyOf(ap))
		if err != nil {
			writeServerError(w, r, "read the run's denied hosts", err)
			return ap, run, false, false
		}
		if denied {
			writeErrorReason(w, http.StatusConflict, reasonApprovalRuleHostDenied, "a person denied this host for this run, so a rule does not decide it")
			return ap, run, false, false
		}
		// A person's until allow lifts their deny only until it lapses; a rule's run approve would outlive it.
		if exceptionEnds != nil && cur.Approve.EgressScope.Normalize() != types.ScopeOnce {
			writeErrorReason(w, http.StatusConflict, reasonApprovalRuleHostDenied,
				"a person denied this host for this run and allowed it only until "+exceptionEnds.UTC().Format(time.RFC3339)+", so a rule does not decide it for the run")
			return ap, run, false, false
		}
		allowed, err := s.serviceEgressHostAllowed(ctx, run, host)
		if err != nil {
			writeServerError(w, r, "resolve capability", err)
			return ap, run, false, false
		}
		if !allowed {
			s.refuse(w, r, authz.Deny(authz.ReasonCapabilityEgressHost, id.String(), "the service identity that created this run is not granted egress host "+host).
				OnRun(ap.RunID).With("host", host))
			return ap, run, false, false
		}
	}
	return ap, run, true, true
}

// personDeniedHost reports whether a person's deny still stands against host on this run. The proxy's cache is what
// enforces a deny, and a replaced proxy starts with none, so a rule reads the rows. The newest decision in force wins,
// so a person can always undo their own deny; a tie goes to the deny. A once decision is spent and a lapsed until is
// over, as in the cache, so neither counts either way, and a rule's approve is not a person's. The approved rows are
// read only once a deny is found: most decisions have none to look for. Only rows of label count (an MCP server's
// key, "" for the agent's): each proxy holds its own decisions, so one's approve never undoes the other's deny.
//
// exceptionEnds is non-nil when only until allows undo the deny: the latest of their expiries, after which the deny
// stands again.
func (s *Server) personDeniedHost(ctx context.Context, runID uuid.UUID, host, label string) (denied bool, exceptionEnds *time.Time, err error) {
	// The database's clock, which the rows' windows are stamped on, is read once, and only when an until row is met.
	var now time.Time
	haveNow := false
	clock := func() (time.Time, error) {
		if !haveNow {
			n, err := s.dbNow(ctx)
			if err != nil {
				return time.Time{}, err
			}
			now, haveNow = n, true
		}
		return now, nil
	}
	inForce := func(state types.ApprovalState) ([]types.ApprovalRequest, error) {
		rows, err := s.runApprovalsOfKinds(ctx, runID, state, []types.ApprovalKind{types.ApprovalEgressDomain})
		if err != nil {
			return nil, err
		}
		var clockErr error
		rows = slices.DeleteFunc(rows, func(ap types.ApprovalRequest) bool {
			lapsed := false
			if clockErr == nil && ap.DecisionScope == types.ScopeUntil && ap.DecisionExpiresAt != nil {
				at, cerr := clock()
				clockErr = cerr
				lapsed = cerr == nil && !at.Before(*ap.DecisionExpiresAt)
			}
			byRule := state == types.ApprovalApproved && strings.HasPrefix(ap.DecidedBy, "policy:")
			return ap.Kind != types.ApprovalEgressDomain || approvalHost(ap) != host || ap.DecisionScope.Normalize() == types.ScopeOnce || lapsed || byRule || mcpSandboxKeyOf(ap) != label
		})
		return rows, clockErr
	}
	denies, err := inForce(types.ApprovalDenied)
	if err != nil || len(denies) == 0 {
		return false, nil, err
	}
	var deniedAt time.Time
	for _, ap := range denies {
		if ap.DecidedAt != nil && ap.DecidedAt.After(deniedAt) {
			deniedAt = *ap.DecidedAt
		}
	}
	allows, err := inForce(types.ApprovalApproved)
	if err != nil {
		return false, nil, err
	}
	undone := false
	for _, ap := range allows {
		if ap.DecidedAt == nil || !ap.DecidedAt.After(deniedAt) {
			continue
		}
		if ap.DecisionScope != types.ScopeUntil {
			return false, nil, nil
		}
		undone = true
		if ap.DecisionExpiresAt == nil { // an until allow with no expiry ends now, on the database's clock
			if _, err := clock(); err != nil {
				return false, nil, err
			}
		}
		if ends := cmp.Or(ap.DecisionExpiresAt, &now); exceptionEnds == nil || ends.After(*exceptionEnds) {
			exceptionEnds = ends
		}
	}
	return !undone, exceptionEnds, nil
}

// rereadApprovalRule is the rule as it stands now. The draft dry run judges the rule it was handed, which no store
// holds yet.
func (s *Server) rereadApprovalRule(ctx context.Context, d *policyDecider) (types.ApprovalRule, error) {
	if d.report {
		return d.rule, nil
	}
	rs, ok := s.cfg.Store.(store.ApprovalRuleStore)
	if !ok {
		return types.ApprovalRule{}, store.ErrNotFound
	}
	return rs.GetApprovalRule(ctx, d.rule.Name)
}

// serviceEgressHostAllowed is the member rule a person deciding their own run meets (authorizeUserDecision's
// egress_host gate), asked at the service's own subjects: its principal and user type, no groups. It is
// capBatch.decide over the named-subject batch capExplain uses, never a second rule order.
func (s *Server) serviceEgressHostAllowed(ctx context.Context, run types.AgentRun, host string) (bool, error) {
	if host == "" {
		return false, nil
	}
	principal := types.CanonicalUserSubject(run.CreatedBy)
	si, err := s.serviceRecord(ctx, strings.TrimPrefix(principal, types.ServicePrincipalPrefix))
	if errors.Is(err, store.ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if !si.Usable() {
		return false, nil
	}
	subj := callerSubjects{users: []string{principal}, userType: si.UserType}
	grants, err := s.cfg.Store.ListCapabilityGrantsFor(ctx, subj.users, nil, subj.userType)
	if err != nil {
		return false, err
	}
	enf, err := s.cfg.Store.GetCapabilityEnforcement(ctx)
	if err != nil {
		return false, err
	}
	restricted, err := s.cfg.Store.ListCapabilityRestrictions(ctx)
	if err != nil {
		return false, err
	}
	allowed, err := explainBatch(s, subj, grants, enf, restricted).allowed(ctx, capEgressHost, host)
	if err != nil || !allowed || !si.SponsorCap {
		return allowed, err
	}
	for _, p := range si.Sponsors() {
		ok, err := s.sponsorEgressHostAllowed(ctx, p, run, host)
		if err != nil || !ok {
			return false, err
		}
	}
	return true, nil
}

// matchApprovalRule evaluates rule against an approval and its run and freezes what matched. AND across fields, OR
// within one; a rule naming neither repos nor presets matches nothing.
func (s *Server) matchApprovalRule(ctx context.Context, rule types.ApprovalRule, ap types.ApprovalRequest, run types.AgentRun) (types.ApprovalPolicyMatch, bool, error) {
	var none types.ApprovalPolicyMatch
	if !policyDecidableKinds[ap.Kind] || ap.GrantID != nil || isExactCallRow(ap) || isMCPSandboxRow(ap) || !slices.Contains(rule.Kinds, ap.Kind) {
		return none, false, nil
	}
	matched := map[string]string{}
	if ap.Kind == types.ApprovalEgressDomain {
		host := approvalHost(ap)
		if host == "" || !slices.Contains(rule.Approve.Hosts, host) {
			return none, false, nil
		}
		matched["host"] = host
	} else {
		tool := approvalTool(ap)
		if tool == "" || !slices.Contains(rule.Approve.Tools, tool) {
			return none, false, nil
		}
		matched["tool"] = tool
	}
	mt := rule.Match
	if len(mt.Repos) == 0 && len(mt.Presets) == 0 {
		return none, false, nil
	}
	if len(mt.Repos) > 0 {
		if run.Repo == "" || !slices.ContainsFunc(mt.Repos, func(r string) bool { return strings.EqualFold(r, run.Repo) }) {
			return none, false, nil
		}
		matched["repo"] = run.Repo
	}
	if len(mt.Presets) > 0 {
		if run.Preset == "" || !slices.Contains(mt.Presets, types.ApprovalRulePreset{Name: run.Preset, Version: run.PresetVersion}) {
			return none, false, nil
		}
		matched["preset"] = fmt.Sprintf("%s@%d", run.Preset, run.PresetVersion)
	}
	if len(mt.CapabilitiesWithin) > 0 {
		caps, err := s.runScopeCapabilities(ctx, run)
		if err != nil {
			return none, false, err
		}
		within := expandPRNames(mt.CapabilitiesWithin)
		if len(caps) == 0 || slices.ContainsFunc(caps, func(c string) bool { return !slices.Contains(within, c) }) {
			return none, false, nil
		}
		matched["capabilities"] = strings.Join(caps, ",")
	}
	return types.ApprovalPolicyMatch{RuleID: rule.ID, RuleName: rule.Name, RuleVersion: rule.Version,
		RuleDigest: approvalRuleDigest(rule), Matched: matched}, true, nil
}

// runScopeCapabilities is the run's GitHub and Azure DevOps capability lists from the envelope dispatch recorded (the
// reader beneath handleGetRunPolicy); a run with no envelope yet has none, so capabilities_within cannot match it.
func (s *Server) runScopeCapabilities(ctx context.Context, run types.AgentRun) ([]string, error) {
	env, _, found, err := s.runEffectivePolicy(ctx, run.ID)
	if err != nil {
		return nil, err
	}
	if !found {
		return nil, nil
	}
	var caps []string
	for _, c := range ghscope.ExpandPR(env.GitHubCapabilities) {
		caps = append(caps, string(c))
	}
	for _, c := range adoscope.ExpandPR(env.AzureDevOpsCapabilities) {
		caps = append(caps, string(c))
	}
	return caps, nil
}

// expandPRNames is a rule's capabilities_within with pr read as its parts on both providers, so a rule
// naming pr matches a run recording pr_create. A new slice: it never aliases names.
func expandPRNames(names []string) []string {
	out := make([]string, 0, len(names))
	for _, n := range names {
		add := []string{n}
		if n == string(adoscope.CapPR) {
			add = []string{string(adoscope.CapPRCreate), string(adoscope.CapPRVote), string(adoscope.CapPRComplete),
				string(ghscope.CapPRWrite), string(ghscope.CapPRReview)}
		}
		for _, a := range add {
			if !slices.Contains(out, a) {
				out = append(out, a)
			}
		}
	}
	return out
}

// approvalTool is a tool_call row's tool name, "" when it names none (a command-only hold matches no rule).
func approvalTool(ap types.ApprovalRequest) string {
	var scope struct {
		Tool string `json:"tool"`
	}
	if json.Unmarshal(ap.RequestedScope, &scope) != nil {
		return ""
	}
	return scope.Tool
}

// approvalRuleDigest names the exact text a decision matched: the mode and spec of that version.
func approvalRuleDigest(rule types.ApprovalRule) string {
	sum := sha256.Sum256(mustJSON(map[string]any{"mode": rule.Mode, "spec": rule.ApprovalRuleSpec}))
	return hex.EncodeToString(sum[:])
}
