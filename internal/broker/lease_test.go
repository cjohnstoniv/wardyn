// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package broker

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/audit"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// leaseFixture wires an APPROVAL-GATED git_pat grant with one already-minted
// approval, so every case below differs only in the approval's stored
// decision_scope — the value the lease turns on.
func leaseFixture(t *testing.T, decScope types.ApprovalScope) (*Broker, *fakeDB, *fakeAudit, uuid.UUID, uuid.UUID) {
	t.Helper()
	b, db, au, _ := newTestBroker(t)
	sec := newMemSecrets()
	sec.m["ado-pat"] = []byte("pat-value-1234567890")
	b.secrets = sec

	runID := uuid.New()
	spec := gitPATSpec("dev.azure.com", "ado-pat", "")
	spec.RequiresApproval = true
	gid := seedGrant(db, runID, spec)
	aid := seedApproval(db, runID, gid, spec.Scope, types.ApprovalApproved)
	db.approvals[aid].mintedJTI = "jti-from-the-first-mint"
	db.approvals[aid].decScope = decScope
	return b, db, au, runID, gid
}

// TestLease_RunScopedDecisionReMints is B2's per-run credential lease: a git_pat
// whose approval the human scoped to `run` may mint again for the rest of that
// run, instead of raising a fresh approval on every git operation.
func TestLease_RunScopedDecisionReMints(t *testing.T) {
	b, db, _, runID, gid := leaseFixture(t, types.ScopeRun)

	minted, err := b.MintForGrant(gateCtx(runID), callerFor(runID), gid)
	if err != nil {
		t.Fatalf("run-scoped re-mint: %v, want a leased mint", err)
	}
	if minted.Token != "pat-value-1234567890" {
		t.Fatalf("leased mint token = %q, want the stored PAT value", minted.Token)
	}
	// The first mint's burn is untouched: a lease re-mints, it does not re-burn.
	for _, a := range db.approvals {
		if a.mintedJTI != "jti-from-the-first-mint" {
			t.Fatalf("minted_jti = %q, want the FIRST mint's jti — a lease must not overwrite the burn", a.mintedJTI)
		}
	}
	// The stream must say a lease widened what one approval authorized (B2's own
	// condition on the feature).
	leaseRows := 0
	for _, r := range db.auditRows {
		if r.action == "credential.mint" && r.outcome == "success" && strings.Contains(r.data, `"lease":true`) {
			leaseRows++
		}
	}
	if leaseRows != 1 {
		t.Fatalf("credential.mint rows marked lease=true: %d, want 1 — a lease mint must be distinguishable from the human's own", leaseRows)
	}
}

// TestLease_NormalizedLegacyDecisionIsNotALease pins the raw-vs-Normalize()
// comparison.
//
// Every credential approval decided before the lease existed carries an empty
// decision_scope: the column's NOT NULL DEFAULT, and api.decide refused any
// explicit scope on a credential approval. types.ApprovalScope.Normalize()
// deliberately maps "" to ScopeRun ("those already meant run-scoped"), which
// is right for egress and catastrophic here — comparing normalized would turn
// EVERY legacy approval in EVERY deployment into a standing re-mint lease on
// upgrade, silently deleting the single-use guarantee those decisions were
// made under. The assertion below pins that: a decision whose Normalize() is
// ScopeRun must still fail closed with ErrAlreadyMinted.
func TestLease_NormalizedLegacyDecisionIsNotALease(t *testing.T) {
	legacy := types.ApprovalScope("")
	if legacy.Normalize() != types.ScopeRun {
		t.Fatalf("precondition: legacy scope Normalize() = %q, want %q — this test is only meaningful while Normalize() widens the empty value",
			legacy.Normalize(), types.ScopeRun)
	}

	b, _, _, runID, gid := leaseFixture(t, legacy)
	if _, err := b.MintForGrant(gateCtx(runID), callerFor(runID), gid); !errors.Is(err, ErrAlreadyMinted) {
		t.Fatalf("legacy empty decision_scope: err=%v, want ErrAlreadyMinted — Normalize()d it reads as `run`, and comparing it that way would lease every shipped approval", err)
	}
}

// TestLease_BoundedByScopeKindAndState pins the other three conditions, each of
// which is a distinct way the lease must NOT open.
func TestLease_BoundedByScopeKindAndState(t *testing.T) {
	// `once` — the human explicitly chose the tightest scope.
	b, _, _, runID, gid := leaseFixture(t, types.ScopeOnce)
	if _, err := b.MintForGrant(gateCtx(runID), callerFor(runID), gid); !errors.Is(err, ErrAlreadyMinted) {
		t.Fatalf("once-scoped decision: err=%v, want ErrAlreadyMinted", err)
	}

	// A different kind with the same run-scoped decision: the lease is git_pat
	// only. github_token is brokered proxy-side and re-minting it from a sandbox
	// is exactly what single-use exists to stop.
	b2, db2, _, _ := newTestBroker(t)
	runID2 := uuid.New()
	ghSpec := githubGrantSpec(t, true)
	gid2 := seedGrant(db2, runID2, ghSpec)
	aid2 := seedApproval(db2, runID2, gid2, ghSpec.Scope, types.ApprovalApproved)
	db2.approvals[aid2].mintedJTI = "jti-1"
	db2.approvals[aid2].decScope = types.ScopeRun
	if _, err := b2.MintForGrant(gateCtx(runID2), callerFor(runID2), gid2); !errors.Is(err, ErrAlreadyMinted) {
		t.Fatalf("github_token with a run-scoped decision: err=%v, want ErrAlreadyMinted — the lease is git_pat only", err)
	}

	// SCOPE DRIFT: the grant's scope no longer matches what the human approved.
	// The lease is per-run PER SCOPE, so it must not carry over to a different
	// (host, secret) pairing.
	b3, db3, _, runID3, gid3 := leaseFixture(t, types.ScopeRun)
	for _, a := range db3.approvals {
		a.scope = json.RawMessage(`{"host":"gitlab.com","secret_name":"other-pat"}`)
	}
	if _, err := b3.MintForGrant(gateCtx(runID3), callerFor(runID3), gid3); !errors.Is(err, ErrAlreadyMinted) {
		t.Fatalf("scope drift under a run-scoped decision: err=%v, want ErrAlreadyMinted", err)
	}

	// REVOKED RUN: the kill-switch still kills a leased re-mint. This is the
	// property that makes "revoke at run end" true rather than aspirational.
	b4, db4, _, runID4, gid4 := leaseFixture(t, types.ScopeRun)
	db4.revokedRuns[runID4] = true
	if _, err := b4.MintForGrant(gateCtx(runID4), callerFor(runID4), gid4); !errors.Is(err, ErrRunRevoked) {
		t.Fatalf("leased re-mint on a revoked run: err=%v, want ErrRunRevoked", err)
	}
}

// ---- a lease ends when the policy it was decided under is no longer in force ----

// leaseOutcome names what a mint answered, so one table reads across every kind of error.
func leaseOutcome(err error) string {
	var pend ErrApprovalPending
	var den ErrApprovalDenied
	switch {
	case err == nil:
		return "minted"
	case errors.As(err, &pend):
		return "pending"
	case errors.As(err, &den):
		return "denied"
	case errors.Is(err, ErrAlreadyMinted):
		return "already_minted"
	case errors.Is(err, ErrScopeMismatch):
		return "scope_mismatch"
	case errors.Is(err, ErrNotApproved):
		return "not_approved"
	case errors.Is(err, types.ErrApprovalPolicyUnknown):
		return "policy_unknown"
	}
	return "other: " + err.Error()
}

// seededLease is leaseFixture's one approval, and its id.
func seededLease(t *testing.T, db *fakeDB) *fakeApproval {
	t.Helper()
	if len(db.approvals) != 1 {
		t.Fatalf("the fixture holds %d approvals, want 1", len(db.approvals))
	}
	for _, a := range db.approvals {
		return a
	}
	return nil
}

// TestLease_EndedLeaseTable is the lease rule of ensureApproval and of the hinted mint, end to end over the fake. "stale" means
// the run's egress was edited in place after the row was decided, so the row's stamp is no longer current.
func TestLease_EndedLeaseTable(t *testing.T) {
	const (
		gitPAT      = "git_pat"
		githubToken = "github_token"
	)
	for _, c := range []struct {
		name       string
		kind       string
		state      types.ApprovalState
		decScope   types.ApprovalScope
		stale      bool
		minted     bool
		unstamped  bool // raised before the stamp existed (generation 0)
		scopeDrift bool
		want       string
		wantCancel int
	}{
		{name: "lease, current, minted: a leased re-mint", kind: gitPAT, state: types.ApprovalApproved, decScope: types.ScopeRun, minted: true, want: "minted"},
		{name: "lease, current, unminted: the first mint", kind: gitPAT, state: types.ApprovalApproved, decScope: types.ScopeRun, want: "minted"},
		{name: "lease, stale, minted: closed and asked again", kind: gitPAT, state: types.ApprovalApproved, decScope: types.ScopeRun, stale: true, minted: true, want: "pending", wantCancel: 1},
		{name: "lease, stale, unminted: closed and asked again", kind: gitPAT, state: types.ApprovalApproved, decScope: types.ScopeRun, stale: true, want: "pending", wantCancel: 1},
		{name: "lease, unstamped (generation 0), minted: closed and asked again", kind: gitPAT, state: types.ApprovalApproved, decScope: types.ScopeRun, unstamped: true, minted: true, want: "pending", wantCancel: 1},
		{name: "run-scoped, another scope, stale: not a lease", kind: gitPAT, state: types.ApprovalApproved, decScope: types.ScopeRun, stale: true, scopeDrift: true, want: "scope_mismatch"},
		{name: "once, stale, unminted: mints once", kind: gitPAT, state: types.ApprovalApproved, decScope: types.ScopeOnce, stale: true, want: "minted"},
		{name: "once, stale, minted: already minted", kind: gitPAT, state: types.ApprovalApproved, decScope: types.ScopeOnce, stale: true, minted: true, want: "already_minted"},
		{name: "empty scope, stale, unminted: mints once", kind: gitPAT, state: types.ApprovalApproved, decScope: "", stale: true, want: "minted"},
		{name: "empty scope, stale, minted: already minted", kind: gitPAT, state: types.ApprovalApproved, decScope: "", stale: true, minted: true, want: "already_minted"},
		{name: "github_token run-scoped, stale, unminted: mints once", kind: githubToken, state: types.ApprovalApproved, decScope: types.ScopeRun, stale: true, want: "minted"},
		{name: "github_token run-scoped, stale, minted: already minted", kind: githubToken, state: types.ApprovalApproved, decScope: types.ScopeRun, stale: true, minted: true, want: "already_minted"},
		{name: "PENDING, stale: closed and asked again", kind: gitPAT, state: types.ApprovalPending, stale: true, want: "pending", wantCancel: 1},
	} {
		t.Run(c.name, func(t *testing.T) {
			b, db, _, _ := newTestBroker(t)
			sec := newMemSecrets()
			sec.m["ado-pat"] = []byte("pat-value-1234567890")
			b.secrets = sec
			runID := uuid.New()
			spec := gitPATSpec("dev.azure.com", "ado-pat", "")
			if c.kind == githubToken {
				spec = githubGrantSpec(t, true)
			}
			spec.RequiresApproval = true
			gid := seedGrant(db, runID, spec)
			aid := seedApproval(db, runID, gid, spec.Scope, c.state)
			ap := db.approvals[aid]
			ap.decScope = c.decScope
			if c.minted {
				ap.mintedJTI = "jti-from-the-first-mint"
			}
			if c.unstamped {
				ap.policyGen, ap.policyDigest = 0, ""
			}
			if c.scopeDrift {
				ap.scope = json.RawMessage(`{"host":"gitlab.com","secret_name":"other-pat"}`)
			}
			if c.stale {
				db.runs[runID] = editedRun()
			}

			_, err := b.MintForGrant(gateCtx(runID), callerFor(runID), gid)
			if got := leaseOutcome(err); got != c.want {
				t.Fatalf("MintForGrant = %s (%v), want %s", got, err, c.want)
			}
			cancels := db.auditEvents("approval.cancel")
			if len(cancels) != c.wantCancel {
				t.Fatalf("approval.cancel rows = %d, want %d", len(cancels), c.wantCancel)
			}
			if c.wantCancel == 0 {
				if ap.state != c.state {
					t.Fatalf("the row moved to %s, want it untouched", ap.state)
				}
				return
			}
			if ap.state != types.ApprovalCancelled || ap.decidedBy != "system" || ap.reason != "policy_changed" {
				t.Fatalf("the old row = %+v, want CANCELLED by the system for policy_changed", ap)
			}
			var pend ErrApprovalPending
			if !errors.As(err, &pend) || pend.ApprovalID == aid {
				t.Fatalf("answer = %v, want the replacement's id, not the closed %s", err, aid)
			}
			want := types.ApprovalPolicyStamp{Generation: 1, Digest: "d1"} // the fake run's one policy
			if c.stale {
				want = types.ApprovalPolicyStamp{Generation: 2, Digest: "d2"}
			}
			if got := stampOf(t, db, gid); got != want {
				t.Fatalf("the replacement's stamp = %+v, want %+v", got, want)
			}
			assertPolicyCancelRow(t, cancels, runID, aid)
			for _, r := range db.auditRows {
				if r.action == "approval.cancel" && !r.preCommit {
					t.Fatalf("the approval.cancel row was written after the commit, want it in the close's transaction")
				}
			}
			if n := len(db.mintAudits()); n != 0 {
				t.Fatalf("credential.mint rows = %d, want 0", n)
			}
		})
	}
}

// TestLease_StaleLeaseSIEMAfterCommit: the SIEM copy of the close goes out after the commit, once, and not at all
// when the audit row could not be written (the close then rolls back and the lease stays as it was).
func TestLease_StaleLeaseSIEMAfterCommit(t *testing.T) {
	b, db, _, runID, gid := leaseFixture(t, types.ScopeRun)
	sink := &recordingSink{}
	b.WithSIEM(sink)
	db.runs[runID] = editedRun()
	if _, err := b.MintForGrant(gateCtx(runID), callerFor(runID), gid); leaseOutcome(err) != "pending" {
		t.Fatalf("MintForGrant = %v, want pending", err)
	}
	events, _ := sink.snapshot()
	if len(events) != 1 || events[0].Action != "approval.cancel" {
		t.Fatalf("SIEM events = %+v, want exactly one approval.cancel", events)
	}

	// An audit append failure in the close's transaction.
	b2, db2, _, runID2, gid2 := leaseFixture(t, types.ScopeRun)
	sink2 := &recordingSink{}
	b2.WithSIEM(sink2)
	db2.journal, db2.failAudit = true, "approval.cancel"
	db2.runs[runID2] = editedRun()
	lease := seededLease(t, db2)
	_, err := b2.MintForGrant(gateCtx(runID2), callerFor(runID2), gid2)
	if err == nil || leaseOutcome(err) == "pending" || errors.Is(err, types.ErrApprovalPolicyUnknown) {
		t.Fatalf("MintForGrant = %v, want the audit write's error", err)
	}
	if lease.state != types.ApprovalApproved || lease.decidedBy != "" || lease.reason != "" {
		t.Fatalf("the lease = %+v, want it untouched", lease)
	}
	if len(db2.approvals) != 1 || len(db2.auditEvents("approval.cancel")) != 0 {
		t.Fatalf("%d approvals, %d cancel rows; want the lease alone and 0 rows", len(db2.approvals), len(db2.auditEvents("approval.cancel")))
	}
	if events, _ := sink2.snapshot(); len(events) != 0 {
		t.Fatalf("SIEM events = %d, want 0 for a close that rolled back", len(events))
	}
}

// TestLease_PauseOrAbandonFirst: a lease a pause already ended (EXPIRED) gets a fresh PENDING row and no cancel
// row; a policy change that was abandoned before the raise leaves the lease current, and it mints.
func TestLease_PauseOrAbandonFirst(t *testing.T) {
	b, db, _, runID, gid := leaseFixture(t, types.ScopeRun)
	seededLease(t, db).state = types.ApprovalExpired
	db.runs[runID] = editedRun()
	if _, err := b.MintForGrant(gateCtx(runID), callerFor(runID), gid); leaseOutcome(err) != "pending" || len(db.approvals) != 2 || len(db.auditEvents("approval.cancel")) != 0 {
		t.Fatalf("a pause first: err %v, %d rows, %d cancel rows; want pending, 2, 0", err, len(db.approvals), len(db.auditEvents("approval.cancel")))
	}

	b2, db2, _, runID2, gid2 := leaseFixture(t, types.ScopeRun)
	abandoned := editedRun()
	abandoned.gens[1].Abandoned = true
	db2.runs[runID2] = abandoned
	if _, err := b2.MintForGrant(gateCtx(runID2), callerFor(runID2), gid2); err != nil || len(db2.auditEvents("approval.cancel")) != 0 {
		t.Fatalf("an abandon first: err %v, %d cancel rows; want a leased re-mint and 0", err, len(db2.auditEvents("approval.cancel")))
	}
}

// replacementPending is the other request's work between B's raise and B's mint: the policy changes, A closes the
// lease and raises the replacement. It runs inside the fake's lock, so it only edits maps.
func replacementPending(db *fakeDB, lease *fakeApproval, replacement types.ApprovalState) (id uuid.UUID) {
	db.runs[lease.runID] = editedRun()
	lease.state, lease.decidedBy, lease.reason = types.ApprovalCancelled, "system", "policy_changed"
	data, _ := json.Marshal(map[string]any{"approval_id": lease.id.String(), "run_id": lease.runID.String(), "reason": "policy_changed",
		"count": 1, "by_kind": map[string]int{"credential": 1}})
	runID := lease.runID
	db.auditRows = append(db.auditRows, auditRow{runID: &runID, actorType: types.ActorSystem, actor: "wardyn/approval-cancel",
		action: "approval.cancel", target: runID.String(), outcome: "success", data: string(data)})
	db.nextSeq++
	id = uuid.New()
	db.approvals[id] = &fakeApproval{id: id, runID: runID, grantID: lease.grantID, kind: "credential", scope: lease.scope,
		state: replacement, seq: db.nextSeq, policyGen: 2, policyDigest: "d2"}
	if replacement == types.ApprovalApproved {
		db.approvals[id].decScope = types.ScopeRun
	}
	return id
}

// TestLease_EndsUnderTheMint: the lease is current when B raises and ended when B mints.
func TestLease_EndsUnderTheMint(t *testing.T) {
	t.Run("another request closed it and raised the replacement", func(t *testing.T) {
		b, db, _, runID, gid := leaseFixture(t, types.ScopeRun)
		lease := seededLease(t, db)
		var replacement uuid.UUID
		db.beforeGrantJoin = func() { replacement = replacementPending(db, lease, types.ApprovalPending) }
		_, err := b.MintForGrant(gateCtx(runID), callerFor(runID), gid)
		var pend ErrApprovalPending
		if !errors.As(err, &pend) || pend.ApprovalID != replacement || replacement == uuid.Nil {
			t.Fatalf("MintForGrant = %v, want ErrApprovalPending for the replacement %s", err, replacement)
		}
		if hasStmt(db, "insert") || len(db.approvals) != 2 {
			t.Fatalf("B inserted a row of its own: %d approvals, statements %v", len(db.approvals), db.stmtOrder())
		}
		assertPolicyCancelRow(t, db.auditEvents("approval.cancel"), runID, lease.id)
		if n := len(db.mintAudits()); n != 0 {
			t.Fatalf("credential.mint rows = %d, want 0", n)
		}
	})

	t.Run("a stale lease nobody closed", func(t *testing.T) {
		b, db, _, runID, gid := leaseFixture(t, types.ScopeRun)
		lease := seededLease(t, db)
		db.beforeGrantJoin = func() { db.runs[runID] = editedRun() }
		_, err := b.MintForGrant(gateCtx(runID), callerFor(runID), gid)
		var pend ErrApprovalPending
		if !errors.As(err, &pend) || pend.ApprovalID == lease.id || len(db.approvals) != 2 {
			t.Fatalf("MintForGrant = %v with %d approvals, want ErrApprovalPending for a new row", err, len(db.approvals))
		}
		assertPolicyCancelRow(t, db.auditEvents("approval.cancel"), runID, lease.id)
		if lease.state != types.ApprovalCancelled || lease.reason != "policy_changed" {
			t.Fatalf("the lease = %+v, want CANCELLED for policy_changed", lease)
		}
	})

	t.Run("two ends in a row answer 503", func(t *testing.T) {
		b, db, _, runID, gid := leaseFixture(t, types.ScopeRun)
		lease := seededLease(t, db)
		db.beforeGrantJoin = func() {
			replacementPending(db, lease, types.ApprovalApproved) // the replacement is decided at once...
			db.beforeGrantJoin = func() {                         // ...and the policy changes again before it mints
				third := editedRun()
				third.gens = append(third.gens, types.PolicyGeneration{Generation: 3, Digest: "d3", TokenIDs: []string{types.InPlaceEditMarkerPrefix + "b"}})
				db.runs[runID] = third
			}
		}
		_, err := b.MintForGrant(gateCtx(runID), callerFor(runID), gid)
		if !errors.Is(err, errLeaseEnded) || !errors.Is(err, types.ErrApprovalPolicyUnknown) {
			t.Fatalf("MintForGrant = %v, want errLeaseEnded, which answers 503 approval_policy_unknown", err)
		}
		if n := len(db.mintAudits()); n != 0 {
			t.Fatalf("credential.mint rows = %d, want 0", n)
		}
	})
}

// TestLease_HintedMintFailClosed: the hinted mint tells the system's policy close apart from every other end.
func TestLease_HintedMintFailClosed(t *testing.T) {
	for _, c := range []struct {
		name      string
		state     types.ApprovalState
		decidedBy string
		reason    string
		minted    bool
		want      error
	}{
		{name: "CANCELLED policy_changed by the system", state: types.ApprovalCancelled, decidedBy: "system", reason: "policy_changed", want: errLeaseEnded},
		{name: "CANCELLED policy_changed by the system, minted", state: types.ApprovalCancelled, decidedBy: "system", reason: "policy_changed", minted: true, want: errLeaseEnded},
		{name: "CANCELLED policy_changed by a person", state: types.ApprovalCancelled, decidedBy: "alice", reason: "policy_changed", want: ErrNotApproved},
		{name: "CANCELLED run_killed", state: types.ApprovalCancelled, decidedBy: "system", reason: "run_killed", want: ErrNotApproved},
		{name: "CANCELLED run_killed, minted", state: types.ApprovalCancelled, decidedBy: "system", reason: "run_killed", minted: true, want: ErrAlreadyMinted},
		{name: "EXPIRED (a pause)", state: types.ApprovalExpired, want: ErrNotApproved},
		{name: "EXPIRED (a pause), minted", state: types.ApprovalExpired, minted: true, want: ErrAlreadyMinted},
		{name: "DENIED", state: types.ApprovalDenied, decidedBy: "alice", reason: "no", want: ErrNotApproved},
	} {
		t.Run(c.name, func(t *testing.T) {
			b, db, _, runID, gid := leaseFixture(t, types.ScopeRun)
			lease := seededLease(t, db)
			lease.state, lease.decidedBy, lease.reason = c.state, c.decidedBy, c.reason
			if !c.minted {
				lease.mintedJTI = ""
			}
			if _, err := b.mint(gateCtx(runID), callerFor(runID), gid, lease.id); !errors.Is(err, c.want) {
				t.Fatalf("mint = %v, want %v", err, c.want)
			}
			if n := len(db.mintAudits()); n != 0 {
				t.Fatalf("credential.mint rows = %d, want 0", n)
			}
		})
	}

	// A denial reaches MintForGrant as a denial, and a person's policy_changed cancel is the person's.
	b, db, _, runID, gid := leaseFixture(t, types.ScopeRun)
	lease := seededLease(t, db)
	lease.state, lease.decidedBy, lease.reason = types.ApprovalDenied, "alice", "no"
	if _, err := b.MintForGrant(gateCtx(runID), callerFor(runID), gid); leaseOutcome(err) != "denied" {
		t.Fatalf("a denied lease: %v, want ErrApprovalDenied", err)
	}
}

// TestLease_AnotherSubjectFailsClosed: a lease stamped for an MCP server is not the run's proxy's to mint or
// to close, whether the policy changed or not, and the answer is not asked again.
func TestLease_AnotherSubjectFailsClosed(t *testing.T) {
	for _, stale := range []bool{false, true} {
		b, db, _, runID, gid := leaseFixture(t, types.ScopeRun)
		lease := seededLease(t, db)
		lease.policyMCP, lease.policyGen, lease.policyDigest = "files", 0, "mcp-d1"
		db.mcp["files"] = []fakeMCPRow{{state: "ready", digest: "mcp-d1", jti: fakeRunJTI, grants: []uuid.UUID{gid}}}
		if stale {
			db.mcp["files"][0].digest = "mcp-d2"
		}
		// The run's proxy is not the grant's subject: the MCP sandbox holds it.
		_, err := b.MintForGrant(gateCtx(runID), callerFor(runID), gid)
		if !errors.Is(err, types.ErrApprovalPolicyUnknown) || errors.Is(err, errLeaseEnded) {
			t.Fatalf("stale=%v: MintForGrant = %v, want ErrApprovalPolicyUnknown from the subject check", stale, err)
		}
		if lease.state != types.ApprovalApproved || len(db.approvals) != 1 || len(db.auditEvents("approval.cancel")) != 0 || len(db.mintAudits()) != 0 {
			t.Fatalf("stale=%v: the lease = %+v, %d approvals, %d cancels, %d mints; want nothing changed", stale, lease, len(db.approvals), len(db.auditEvents("approval.cancel")), len(db.mintAudits()))
		}
	}

	// At the commit: a hinted mint by a caller whose stamp names another subject is refused, nothing minted.
	b, db, _, runID, gid := leaseFixture(t, types.ScopeRun)
	lease := seededLease(t, db)
	lease.policyMCP, lease.policyGen, lease.policyDigest = "files", 0, "mcp-d1"
	if _, err := b.mint(gateCtx(runID), callerFor(runID), gid, lease.id); !errors.Is(err, types.ErrApprovalPolicyUnknown) || errors.Is(err, errLeaseEnded) {
		t.Fatalf("a lease of another subject at the commit: %v, want ErrApprovalPolicyUnknown", err)
	}
	if n := len(db.mintAudits()); n != 0 {
		t.Fatalf("credential.mint rows = %d, want 0", n)
	}
}

// TestLease_MCPServerOwnLease: the holding MCP server's own lease follows its sandbox digest: current it re-mints,
// moved it ends and is asked again, and the run's proxy meets ErrApprovalPolicyUnknown, closing nothing.
func TestLease_MCPServerOwnLease(t *testing.T) {
	mcpCtx := func(runID uuid.UUID) context.Context { return audit.WithMCPSandbox(gateCtx(runID), "files") }
	for _, c := range []struct {
		name   string
		digest string // the sandbox rows' digest now
		want   string
	}{
		{name: "digest unchanged: a leased re-mint", digest: "mcp-d1", want: "minted"},
		{name: "digest moved: closed and asked again", digest: "mcp-d2", want: "pending"},
	} {
		t.Run(c.name, func(t *testing.T) {
			b, db, _, runID, gid := leaseFixture(t, types.ScopeRun)
			lease := seededLease(t, db)
			lease.policyMCP, lease.policyGen, lease.policyDigest = "files", 0, "mcp-d1"
			db.mcp["files"] = []fakeMCPRow{{state: "ready", digest: c.digest, jti: fakeRunJTI, grants: []uuid.UUID{gid}}}
			_, err := b.MintForGrant(mcpCtx(runID), callerFor(runID), gid)
			if got := leaseOutcome(err); got != c.want {
				t.Fatalf("MintForGrant = %s (%v), want %s", got, err, c.want)
			}
			if c.want == "pending" {
				if st := stampOf(t, db, gid); st.MCPServer != "files" || st.Digest != "mcp-d2" {
					t.Fatalf("the replacement's stamp = %+v, want the server's new digest", st)
				}
			}
		})
	}
}

// decodedData reads an audit event's data object.
func decodedData(t *testing.T, raw json.RawMessage) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatalf("decode audit data %s: %v", raw, err)
	}
	return m
}

// TestLease_CancelRowIsSentAsStored: the SIEM copy of a close is the stored row, field by field: its data (with the
// run's workload and no owner, which would need a sealer), its actor, target and outcome, and the two chain
// hashes the database computed. A lease close and a stale PENDING close both.
func TestLease_CancelRowIsSentAsStored(t *testing.T) {
	for _, c := range []struct {
		name  string
		state types.ApprovalState
		scope types.ApprovalScope
	}{
		{name: "a lease close", state: types.ApprovalApproved, scope: types.ScopeRun},
		{name: "a stale PENDING close", state: types.ApprovalPending},
	} {
		t.Run(c.name, func(t *testing.T) {
			b, db, _, runID, gid := leaseFixture(t, types.ScopeRun)
			sink := &recordingSink{}
			b.WithSIEM(sink)
			lease := seededLease(t, db)
			lease.state, lease.decScope = c.state, c.scope
			db.runs[runID] = editedRun()
			ctx := audit.WithRunIdentity(gateCtx(runID), "alice", "", "wl-1")
			if _, err := b.MintForGrant(ctx, callerFor(runID), gid); leaseOutcome(err) != "pending" {
				t.Fatalf("MintForGrant = %v, want pending", err)
			}
			stored, sent := db.auditEvents("approval.cancel"), func() []types.AuditEvent { e, _ := sink.snapshot(); return e }()
			if len(stored) != 1 || len(sent) != 1 {
				t.Fatalf("%d stored rows, %d sent; want 1 and 1", len(stored), len(sent))
			}
			s, o := stored[0], sent[0]
			if s.Action != o.Action || s.Actor != o.Actor || s.ActorType != o.ActorType || s.Target != o.Target || s.Outcome != o.Outcome {
				t.Fatalf("stored %+v, sent %+v; want the same actor, action, target and outcome", s, o)
			}
			if s.PrevHash == "" || s.RowHash == "" || s.PrevHash != o.PrevHash || s.RowHash != o.RowHash {
				t.Fatalf("hashes stored (%q, %q), sent (%q, %q); want both set and equal", s.PrevHash, s.RowHash, o.PrevHash, o.RowHash)
			}
			sd, od := decodedData(t, s.Data), decodedData(t, o.Data)
			if !reflect.DeepEqual(sd, od) {
				t.Fatalf("stored data %v, sent data %v; want them equal", sd, od)
			}
			if sd["run_workload"] != "wl-1" || sd["run_owner"] != nil {
				t.Fatalf("data %v, want the workload and no owner", sd)
			}
		})
	}
}

// cancelPrep is a prepare func that seals the run's owner, as the daemon's seal does: the owner becomes a sealed
// marker and a field of its own says the row was prepared. It records each event it was handed and whether a
// transaction was open at the time; hook, when set, runs first with the call's number.
type cancelPrep struct {
	db    *fakeDB
	calls []types.AuditEvent
	inTx  bool
	hook  func(call int)
	err   error
}

func (p *cancelPrep) prepare(_ context.Context, ev types.AuditEvent) (types.AuditEvent, error) {
	p.calls = append(p.calls, ev)
	p.db.mu.Lock()
	p.inTx = p.inTx || p.db.openTx > 0
	p.db.mu.Unlock()
	if p.hook != nil {
		p.hook(len(p.calls))
	}
	if p.err != nil {
		return ev, p.err
	}
	var m map[string]any
	if err := json.Unmarshal(ev.Data, &m); err != nil {
		return ev, err
	}
	if owner, ok := m[audit.RunOwnerKey].(string); ok {
		m[audit.RunOwnerKey] = "sealed:" + owner
	}
	m["prepared"] = true
	data, _ := json.Marshal(m)
	ev.Data = data
	return ev, nil
}

// cancelLeaseFixture is a stale lease (or stale PENDING row) of a run under an edited policy, a broker holding
// prep and a sink, and a context carrying the run's identity.
func cancelLeaseFixture(t *testing.T, pending bool) (*Broker, *fakeDB, *cancelPrep, *recordingSink, context.Context, uuid.UUID, uuid.UUID) {
	t.Helper()
	b, db, _, runID, gid := leaseFixture(t, types.ScopeRun)
	db.journal, db.stampsRuns = true, true
	sink := &recordingSink{}
	prep := &cancelPrep{db: db}
	b.WithSIEM(sink).WithAuditPrepare(prep.prepare)
	lease := seededLease(t, db)
	if pending {
		lease.state, lease.decScope = types.ApprovalPending, ""
	}
	db.runs[runID] = editedRun()
	return b, db, prep, sink, audit.WithRunIdentity(gateCtx(runID), "alice", "", "wl-1"), runID, gid
}

// TestLease_PreparedCancelRowIsSentAsStored: with a prepare func the row is prepared before the transaction (the
// identity and policy stamp already on it), inserted unchanged, and sent unchanged: the DB copy and the sink copy are
// the same bytes, sealed marker included. A lease close and a stale PENDING close both.
func TestLease_PreparedCancelRowIsSentAsStored(t *testing.T) {
	for _, pending := range []bool{false, true} {
		t.Run(map[bool]string{false: "a lease close", true: "a stale PENDING close"}[pending], func(t *testing.T) {
			b, db, prep, sink, ctx, runID, gid := cancelLeaseFixture(t, pending)
			if _, err := b.MintForGrant(ctx, callerFor(runID), gid); leaseOutcome(err) != "pending" {
				t.Fatalf("MintForGrant = %v, want pending", err)
			}
			if len(prep.calls) != 1 || prep.inTx {
				t.Fatalf("prepare called %d times, in a transaction: %t; want once, outside any", len(prep.calls), prep.inTx)
			}
			before := decodedData(t, prep.calls[0].Data)
			if before[audit.RunOwnerKey] != "alice" || before[audit.RunWorkloadKey] != "wl-1" || before[audit.PolicyDigestDatum] == nil {
				t.Fatalf("data handed to prepare = %v, want the run identity and the policy stamp already on it", before)
			}
			stored, sent := db.auditEvents("approval.cancel"), func() []types.AuditEvent { e, _ := sink.snapshot(); return e }()
			if len(stored) != 1 || len(sent) != 1 {
				t.Fatalf("%d stored rows, %d sent; want 1 and 1", len(stored), len(sent))
			}
			if sent[0].ID != prep.calls[0].ID {
				t.Fatalf("sent id %s, prepared id %s; want the prepared event's", sent[0].ID, prep.calls[0].ID)
			}
			sd, od := decodedData(t, stored[0].Data), decodedData(t, sent[0].Data)
			if !reflect.DeepEqual(sd, od) || sd[audit.RunOwnerKey] != "sealed:alice" || sd["prepared"] != true {
				t.Fatalf("stored data %v, sent data %v; want them equal, owner sealed", sd, od)
			}
			if sd[audit.PolicyDigestDatum] != before[audit.PolicyDigestDatum] || sd[audit.PolicyGenerationDatum] != before[audit.PolicyGenerationDatum] {
				t.Fatalf("policy stamp changed between prepare and insert: %v then %v", before, sd)
			}
			if stored[0].PrevHash == "" || stored[0].RowHash == "" || stored[0].RowHash != sent[0].RowHash || stored[0].PrevHash != sent[0].PrevHash {
				t.Fatalf("hashes stored (%q, %q), sent (%q, %q); want both set and equal", stored[0].PrevHash, stored[0].RowHash, sent[0].PrevHash, sent[0].RowHash)
			}
		})
	}
}

// TestLease_PrepareErrorClosesNothing: a prepare that fails refuses the mint as an unknown policy, with the lease
// still open, no cancel row and nothing sent.
func TestLease_PrepareErrorClosesNothing(t *testing.T) {
	b, db, prep, sink, ctx, runID, gid := cancelLeaseFixture(t, false)
	prep.err = errors.New("sealing keys unavailable")
	_, err := b.MintForGrant(ctx, callerFor(runID), gid)
	if !errors.Is(err, types.ErrApprovalPolicyUnknown) {
		t.Fatalf("MintForGrant = %v, want ErrApprovalPolicyUnknown", err)
	}
	if st := seededLease(t, db).state; st != types.ApprovalApproved {
		t.Fatalf("the lease is %s, want it still APPROVED", st)
	}
	if n := len(db.auditEvents("approval.cancel")); n != 0 {
		t.Fatalf("%d cancel rows written, want 0", n)
	}
	if sent, _ := sink.snapshot(); len(sent) != 0 || db.openTx != 0 {
		t.Fatalf("%d events sent, %d transactions open; want none", len(sent), db.openTx)
	}
}

// TestLease_CancelPreparedUnderAnotherStampIsRedone: the run's policy stamp moves between the prepare and the
// transaction. The first attempt rolls back with nothing written or sent; the one retry prepares again under the new
// stamp and its row carries that stamp. The run starts revived, so its live token stamps generation 2; the move
// records generation 2 as an in-place edit instead, so that token's proxy enforced both and the stamp is unknown.
// The current generation, and so the lease's own stamp check, is the same on both attempts.
func TestLease_CancelPreparedUnderAnotherStampIsRedone(t *testing.T) {
	b, db, prep, sink, ctx, runID, gid := cancelLeaseFixture(t, false)
	db.runs[runID] = revivedRun()
	prep.hook = func(call int) {
		if call == 1 {
			db.mu.Lock()
			db.runs[runID].gens[1].TokenIDs = []string{types.InPlaceEditMarkerPrefix + "a"}
			db.mu.Unlock()
		}
	}
	if _, err := b.MintForGrant(ctx, callerFor(runID), gid); leaseOutcome(err) != "pending" {
		t.Fatalf("MintForGrant = %v, want pending", err)
	}
	if len(prep.calls) != 2 {
		t.Fatalf("prepare called %d times, want 2 (the retry prepares again)", len(prep.calls))
	}
	stored, sent := db.auditEvents("approval.cancel"), func() []types.AuditEvent { e, _ := sink.snapshot(); return e }()
	if len(stored) != 1 || len(sent) != 1 {
		t.Fatalf("%d stored rows, %d sent; want 1 and 1 (the first attempt left nothing)", len(stored), len(sent))
	}
	if d := decodedData(t, stored[0].Data); d[audit.PolicyDigestDatum] != types.PolicyDigestUnknown || d["prepared"] != true {
		t.Fatalf("stored data %v, want the moved stamp and a prepared row", d)
	}
	if sent[0].ID != prep.calls[1].ID {
		t.Fatalf("sent id %s, want the retry's prepared id %s", sent[0].ID, prep.calls[1].ID)
	}
}

// TestLease_CancelOfAnUnpreparedRowIsRedone: the row the transaction closes is not the one that was prepared (another
// writer changed the grant's live row after the prepare). The first attempt rolls back; the retry prepares the new
// row's event, and only that one is written.
func TestLease_CancelOfAnUnpreparedRowIsRedone(t *testing.T) {
	b, db, prep, sink, ctx, runID, gid := cancelLeaseFixture(t, false)
	lease := seededLease(t, db)
	var other uuid.UUID
	prep.hook = func(call int) {
		if call != 1 {
			return
		}
		db.mu.Lock()
		defer db.mu.Unlock()
		lease.state, lease.decidedBy, lease.reason = types.ApprovalCancelled, "system", "policy_changed"
		other = seedApproval(db, runID, gid, lease.scope, types.ApprovalPending)
	}
	if _, err := b.MintForGrant(ctx, callerFor(runID), gid); leaseOutcome(err) != "pending" {
		t.Fatalf("MintForGrant = %v, want pending", err)
	}
	if len(prep.calls) != 2 {
		t.Fatalf("prepare called %d times, want 2", len(prep.calls))
	}
	stored := db.auditEvents("approval.cancel")
	if len(stored) != 1 || decodedData(t, stored[0].Data)["approval_id"] != other.String() || decodedData(t, stored[0].Data)["prepared"] != true {
		t.Fatalf("stored cancel rows %v; want one, prepared, for approval %s", stored, other)
	}
	if sent, _ := sink.snapshot(); len(sent) != 1 || db.openTx != 0 {
		t.Fatalf("%d events sent, %d transactions open; want 1 and 0", len(sent), db.openTx)
	}
}

// TestLease_CancelStaysUnpreparedTwiceFailsClosed: when the retry is unprepared too, the mint is an unknown policy and
// nothing is written or sent: no unprepared row is ever written. The run starts revived, so its live token stamps
// generation 2; each prepare flips generation 2 between a revive and an in-place edit, which moves that token's stamp
// between (2, d2) and unknown while the current generation stays 2.
func TestLease_CancelStaysUnpreparedTwiceFailsClosed(t *testing.T) {
	b, db, prep, sink, ctx, runID, gid := cancelLeaseFixture(t, false)
	db.runs[runID] = revivedRun()
	prep.hook = func(call int) {
		db.mu.Lock()
		if call%2 == 1 {
			db.runs[runID].gens[1].TokenIDs = []string{types.InPlaceEditMarkerPrefix + "a"}
		} else {
			db.runs[runID].gens[1].TokenIDs = nil
		}
		db.mu.Unlock()
	}
	_, err := b.MintForGrant(ctx, callerFor(runID), gid)
	if !errors.Is(err, types.ErrApprovalPolicyUnknown) {
		t.Fatalf("MintForGrant = %v, want ErrApprovalPolicyUnknown", err)
	}
	if n := len(db.auditEvents("approval.cancel")); n != 0 {
		t.Fatalf("%d cancel rows written, want 0", n)
	}
	if st := seededLease(t, db).state; st != types.ApprovalApproved {
		t.Fatalf("the lease is %s, want it still APPROVED", st)
	}
	if sent, _ := sink.snapshot(); len(sent) != 0 || db.openTx != 0 {
		t.Fatalf("%d events sent, %d transactions open; want none", len(sent), db.openTx)
	}
}

// TestLease_TwoStaleRowsOfOneGrantBothEnd: a stable history with a newer stale PENDING row and an older stale run
// lease of the same grant (the schema makes only PENDING unique). The close loop ends both, so both are prepared
// before the transaction: two distinct cancel rows reach the store and the sink, equal to each other, after two prepares
// (a rollback and retry would make four), and exactly one replacement is raised.
func TestLease_TwoStaleRowsOfOneGrantBothEnd(t *testing.T) {
	b, db, prep, sink, ctx, runID, gid := cancelLeaseFixture(t, false)
	lease := seededLease(t, db)
	newer := seedApproval(db, runID, gid, lease.scope, types.ApprovalPending)
	_, err := b.MintForGrant(ctx, callerFor(runID), gid)
	var pend ErrApprovalPending
	if !errors.As(err, &pend) || pend.ApprovalID == lease.id || pend.ApprovalID == newer {
		t.Fatalf("MintForGrant = %v, want pending on a replacement of neither row", err)
	}
	if len(prep.calls) != 2 || prep.inTx {
		t.Fatalf("prepare called %d times, in a transaction: %t; want twice, outside any", len(prep.calls), prep.inTx)
	}
	pendings := 0
	for _, a := range db.approvals {
		if a.state == types.ApprovalPending {
			pendings++
		}
	}
	if len(db.approvals) != 3 || pendings != 1 || db.approvals[lease.id].state != types.ApprovalCancelled || db.approvals[newer].state != types.ApprovalCancelled {
		t.Fatalf("approvals %d, pending %d; want 3 rows, both old rows CANCELLED and one pending", len(db.approvals), pendings)
	}
	stored, sent := db.auditEvents("approval.cancel"), func() []types.AuditEvent { e, _ := sink.snapshot(); return e }()
	if len(stored) != 2 || len(sent) != 2 {
		t.Fatalf("%d stored rows, %d sent; want 2 and 2", len(stored), len(sent))
	}
	ids := map[any]bool{}
	for i := range stored {
		sd, od := decodedData(t, stored[i].Data), decodedData(t, sent[i].Data)
		ids[sd["approval_id"]] = true
		if !reflect.DeepEqual(sd, od) || sd["prepared"] != true || stored[i].RowHash == "" || stored[i].RowHash != sent[i].RowHash || stored[i].PrevHash != sent[i].PrevHash {
			t.Fatalf("row %d stored %v (%q), sent %v (%q); want equal and prepared", i, sd, stored[i].RowHash, od, sent[i].RowHash)
		}
	}
	if len(ids) != 2 || !ids[lease.id.String()] || !ids[newer.String()] {
		t.Fatalf("cancel rows name approvals %v, want the lease and the newer row, once each", ids)
	}
}

// seedStaleHistory adds n stale rows of lease's grant newer than it, oldest first: run leases (APPROVED, run scope),
// and, when lastPending, a newest PENDING one. A grant holds one PENDING credential row at a time
// (approvals_pending_credential_uniq), so lastPending is for a history with no PENDING row behind it.
func seedStaleHistory(db *fakeDB, lease *fakeApproval, n int, lastPending bool) []uuid.UUID {
	var ids []uuid.UUID
	for i := 0; i < n; i++ {
		state := types.ApprovalApproved
		if lastPending && i == n-1 {
			state = types.ApprovalPending
		}
		id := seedApproval(db, lease.runID, lease.grantID, lease.scope, state)
		if state == types.ApprovalApproved {
			db.approvals[id].decScope = types.ScopeRun
		}
		ids = append(ids, id)
	}
	return ids
}

// wantCancelsFor fails unless exactly the approvals in ids were closed with a prepared cancel row each: prepare ran
// once per row (no retry), and the store and the sink hold the same distinct rows.
func wantCancelsFor(t *testing.T, db *fakeDB, sink *recordingSink, prep *cancelPrep, ids []uuid.UUID) {
	t.Helper()
	stored, sent := db.auditEvents("approval.cancel"), func() []types.AuditEvent { e, _ := sink.snapshot(); return e }()
	if len(prep.calls) != len(ids) || len(stored) != len(ids) || len(sent) != len(ids) || prep.inTx || db.openTx != 0 {
		t.Fatalf("%d prepares (in a transaction: %t), %d stored, %d sent, %d open; want %d of each and none open", len(prep.calls), prep.inTx, len(stored), len(sent), db.openTx, len(ids))
	}
	want := map[string]bool{}
	for _, id := range ids {
		want[id.String()] = true
		if st := db.approvals[id].state; st != types.ApprovalCancelled {
			t.Fatalf("approval %s is %s, want CANCELLED", id, st)
		}
	}
	got := map[any]bool{}
	for i := range stored {
		sd, od := decodedData(t, stored[i].Data), decodedData(t, sent[i].Data)
		got[sd["approval_id"]] = true
		if !reflect.DeepEqual(sd, od) || sd["prepared"] != true || stored[i].RowHash == "" || stored[i].RowHash != sent[i].RowHash || stored[i].PrevHash != sent[i].PrevHash {
			t.Fatalf("row %d stored %v (%q), sent %v (%q); want equal and prepared", i, sd, stored[i].RowHash, od, sent[i].RowHash)
		}
	}
	if len(got) != len(ids) {
		t.Fatalf("cancel rows name %d distinct approvals, want %d", len(got), len(ids))
	}
	for id := range want {
		if !got[id] {
			t.Fatalf("no cancel row for approval %s", id)
		}
	}
}

// TestLease_FiveStaleRowsEndInOneStep: four older stale run leases and a newer stale PENDING row of one grant (nothing
// bounds APPROVED rows in the schema). The mint ends all five in one step, with five distinct prepared cancels stored and
// sent, one replacement, and no retry: five prepares, not ten.
func TestLease_FiveStaleRowsEndInOneStep(t *testing.T) {
	b, db, prep, sink, ctx, runID, gid := cancelLeaseFixture(t, false)
	lease := seededLease(t, db)
	ids := append([]uuid.UUID{lease.id}, seedStaleHistory(db, lease, 4, true)...)
	_, err := b.MintForGrant(ctx, callerFor(runID), gid)
	var pend ErrApprovalPending
	if !errors.As(err, &pend) || slices.Contains(ids, pend.ApprovalID) {
		t.Fatalf("MintForGrant = %v, want pending on a replacement of none of the five", err)
	}
	if len(db.approvals) != 6 {
		t.Fatalf("%d approvals, want 6 (five closed and one replacement)", len(db.approvals))
	}
	wantCancelsFor(t, db, sink, prep, ids)
}

// TestLease_StaleRowsAheadOfAStopperEndAndTheStopperIsHonoured: stale rows newer than a row the close stops at. They end,
// with events for them only, and the older row answers as it stands: a current PENDING row is returned (no replacement),
// a person's denial and a run-end cancel are refusals.
func TestLease_StaleRowsAheadOfAStopperEndAndTheStopperIsHonoured(t *testing.T) {
	for _, c := range []struct {
		name  string
		shape func(a *fakeApproval)
		want  string
	}{
		{"a current PENDING row", func(a *fakeApproval) {
			a.state, a.decScope, a.policyGen, a.policyDigest = types.ApprovalPending, "", 2, "d2"
		}, "pending"},
		{"a person's denial", func(a *fakeApproval) {
			a.state, a.decScope, a.decidedBy, a.reason = types.ApprovalDenied, "", "alice", "no"
		}, "denied"},
		{"a run-end cancel", func(a *fakeApproval) {
			a.state, a.decScope, a.decidedBy, a.reason = types.ApprovalCancelled, "", "system", "run_killed"
		}, "denied"},
	} {
		t.Run(c.name, func(t *testing.T) {
			b, db, prep, sink, ctx, runID, gid := cancelLeaseFixture(t, false)
			stopper := seededLease(t, db)
			c.shape(stopper)
			ids := seedStaleHistory(db, stopper, 3, c.want != "pending")
			_, err := b.MintForGrant(ctx, callerFor(runID), gid)
			got, pend := resultOf(t, err)
			if got != c.want || (c.want == "pending" && pend.ApprovalID != stopper.id) {
				t.Fatalf("MintForGrant = %s %v (%v), want %s on the older row", got, pend, err, c.want)
			}
			if len(db.approvals) != 4 || hasStmt(db, "insert") {
				t.Fatalf("%d approvals, insert: %t; want 4 and no replacement", len(db.approvals), hasStmt(db, "insert"))
			}
			wantCancelsFor(t, db, sink, prep, ids)
		})
	}
}

// TestLease_CandidateLostToAnotherWriterEndsNothingPastIt: the close is one statement, and each row it names is judged on
// its own, so a row that went terminal (or is another subject's) between the re-read and the statement is skipped
// while the older rows behind it would still end. A close that did not end every row of the prefix commits nothing: it
// is rolled back and the history is read afresh, once; the older lease is only ended where no newer row outranks it.
func TestLease_CandidateLostToAnotherWriterEndsNothingPastIt(t *testing.T) {
	runEnded := func(db *fakeDB, id uuid.UUID) func() {
		return func() {
			a := db.approvals[id]
			a.state, a.decidedBy, a.reason = types.ApprovalCancelled, "system", "run_killed"
		}
	}
	untouchedOlder := func(t *testing.T, db *fakeDB, sink *recordingSink, lease *fakeApproval, wantCancels int) {
		t.Helper()
		sent, _ := sink.snapshot()
		if lease.state != types.ApprovalApproved || len(db.auditEvents("approval.cancel")) != wantCancels || len(sent) != wantCancels || db.openTx != 0 {
			t.Fatalf("the older lease is %s, %d cancel rows stored, %d sent, %d open; want it APPROVED, %d of each and none open",
				lease.state, len(db.auditEvents("approval.cancel")), len(sent), db.openTx, wantCancels)
		}
	}
	t.Run("the top candidate turns terminal", func(t *testing.T) {
		b, db, _, sink, ctx, runID, gid := cancelLeaseFixture(t, false)
		oldest := seededLease(t, db)
		ids := seedStaleHistory(db, oldest, 1, false)
		db.beforeClose = runEnded(db, ids[0])
		_, err := b.MintForGrant(ctx, callerFor(runID), gid)
		if got, _ := resultOf(t, err); got != "denied" {
			t.Fatalf("MintForGrant = %v, want the run-end refusal that won", err)
		}
		untouchedOlder(t, db, sink, oldest, 0)
	})
	t.Run("a candidate in the middle turns terminal", func(t *testing.T) {
		b, db, _, sink, ctx, runID, gid := cancelLeaseFixture(t, false)
		oldest := seededLease(t, db)
		middle := seedApproval(db, runID, gid, oldest.scope, types.ApprovalPending)
		newest := seedApproval(db, runID, gid, oldest.scope, types.ApprovalApproved)
		db.approvals[newest].decScope = types.ScopeRun
		db.beforeClose = runEnded(db, middle)
		_, err := b.MintForGrant(ctx, callerFor(runID), gid)
		if got, _ := resultOf(t, err); got != "denied" {
			t.Fatalf("MintForGrant = %v, want the run-end refusal that won", err)
		}
		untouchedOlder(t, db, sink, oldest, 1)
		if st := db.approvals[newest].state; st != types.ApprovalCancelled || decodedData(t, db.auditEvents("approval.cancel")[0].Data)["approval_id"] != newest.String() {
			t.Fatalf("the newest lease is %s; want it the one row ended, with its cancel row", st)
		}
	})
	t.Run("a candidate of another subject is not passed", func(t *testing.T) {
		b, db, _, sink, ctx, runID, gid := cancelLeaseFixture(t, false)
		oldest := seededLease(t, db)
		other := seedApproval(db, runID, gid, oldest.scope, types.ApprovalPending)
		db.approvals[other].policyGen, db.approvals[other].policyDigest, db.approvals[other].policyMCP = 0, "mcp-d0", "other"
		_, err := b.MintForGrant(ctx, callerFor(runID), gid)
		if got, _ := resultOf(t, err); got != "unknown" || db.approvals[other].state != types.ApprovalPending {
			t.Fatalf("MintForGrant = %v, other subject's row %s; want ErrApprovalPolicyUnknown and the row open", err, db.approvals[other].state)
		}
		untouchedOlder(t, db, sink, oldest, 0)
	})
}

// TestLease_StopperAfterPreparationKeepsTheOlderRows: after the cancel rows are prepared, a stopper outranks the rows
// the close would end. A newer current PENDING row arrives, so the older stale lease stays as it was with no cancel row
// written; and an older row in the middle of a prepared prefix turns current, so only the rows ahead of it end.
func TestLease_StopperAfterPreparationKeepsTheOlderRows(t *testing.T) {
	t.Run("a newer current row arrives", func(t *testing.T) {
		b, db, prep, sink, ctx, runID, gid := cancelLeaseFixture(t, false)
		lease := seededLease(t, db)
		var newer uuid.UUID
		prep.hook = func(call int) {
			if call != 1 {
				return
			}
			db.mu.Lock()
			defer db.mu.Unlock()
			newer = seedApproval(db, runID, gid, lease.scope, types.ApprovalPending)
			db.approvals[newer].policyGen, db.approvals[newer].policyDigest = 2, "d2" // current under the edited run
		}
		_, err := b.MintForGrant(ctx, callerFor(runID), gid)
		var pend ErrApprovalPending
		if !errors.As(err, &pend) || pend.ApprovalID != newer {
			t.Fatalf("MintForGrant = %v, want pending on the newer row %s", err, newer)
		}
		if st := lease.state; st != types.ApprovalApproved || len(db.approvals) != 2 || len(db.auditEvents("approval.cancel")) != 0 {
			t.Fatalf("the older lease is %s, %d approvals, %d cancel rows; want it untouched, 2 and 0", st, len(db.approvals), len(db.auditEvents("approval.cancel")))
		}
		if sent, _ := sink.snapshot(); len(sent) != 0 || db.openTx != 0 {
			t.Fatalf("%d events sent, %d transactions open; want none", len(sent), db.openTx)
		}
	})
	t.Run("a row in the middle turns current", func(t *testing.T) {
		b, db, prep, sink, ctx, runID, gid := cancelLeaseFixture(t, false)
		oldest := seededLease(t, db)
		middle := seedApproval(db, runID, gid, oldest.scope, types.ApprovalPending)
		newest := seedApproval(db, runID, gid, oldest.scope, types.ApprovalApproved)
		db.approvals[newest].decScope = types.ScopeRun
		prep.hook = func(call int) {
			if call != 1 {
				return
			}
			db.mu.Lock()
			defer db.mu.Unlock()
			db.approvals[middle].policyGen, db.approvals[middle].policyDigest = 2, "d2"
		}
		_, err := b.MintForGrant(ctx, callerFor(runID), gid)
		var pend ErrApprovalPending
		if !errors.As(err, &pend) || pend.ApprovalID != middle {
			t.Fatalf("MintForGrant = %v, want pending on the middle row %s", err, middle)
		}
		if oldest.state != types.ApprovalApproved || db.approvals[middle].state != types.ApprovalPending || len(db.approvals) != 3 {
			t.Fatalf("oldest %s, middle %s, %d approvals; want the two older rows untouched", oldest.state, db.approvals[middle].state, len(db.approvals))
		}
		stored, sent := db.auditEvents("approval.cancel"), func() []types.AuditEvent { e, _ := sink.snapshot(); return e }()
		if db.approvals[newest].state != types.ApprovalCancelled || len(stored) != 1 || len(sent) != 1 ||
			decodedData(t, stored[0].Data)["approval_id"] != newest.String() {
			t.Fatalf("newest %s, %d stored, %d sent; want it the only one ended, with one cancel row", db.approvals[newest].state, len(stored), len(sent))
		}
	})
}

// TestLease_LongHistoryEndsABatchAtATime: seventy stale run leases of one grant. The first raise ends the newest
// maxStaleHistory of them with their prepared cancels, commits, and answers the retryable unknown-policy error with no
// replacement; the second ends the rest and raises the one replacement. Every row has its own prepared cancel, sent once.
func TestLease_LongHistoryEndsABatchAtATime(t *testing.T) {
	b, db, prep, sink, ctx, runID, gid := cancelLeaseFixture(t, false)
	lease := seededLease(t, db)
	ids := append([]uuid.UUID{lease.id}, seedStaleHistory(db, lease, 69, false)...)
	_, err := b.MintForGrant(ctx, callerFor(runID), gid)
	if !errors.Is(err, errStaleHistoryContinues) || !errors.Is(err, types.ErrApprovalPolicyUnknown) {
		t.Fatalf("first raise = %v, want the retryable unknown-policy answer", err)
	}
	if n, sent := len(db.auditEvents("approval.cancel")), func() int { e, _ := sink.snapshot(); return len(e) }(); n != maxStaleHistory || sent != maxStaleHistory ||
		len(prep.calls) != maxStaleHistory || len(db.approvals) != 70 || hasStmt(db, "insert") {
		t.Fatalf("after one raise: %d cancel rows, %d sent, %d prepares, %d approvals; want %d, %d, %d and 70 with no replacement",
			n, sent, len(prep.calls), len(db.approvals), maxStaleHistory, maxStaleHistory, maxStaleHistory)
	}
	_, err = b.MintForGrant(ctx, callerFor(runID), gid)
	var pend ErrApprovalPending
	if !errors.As(err, &pend) || slices.Contains(ids, pend.ApprovalID) {
		t.Fatalf("second raise = %v, want pending on a replacement", err)
	}
	if len(db.approvals) != 71 || len(prep.calls) != 70 || db.openTx != 0 {
		t.Fatalf("%d approvals, %d prepares; want 71 and 70", len(db.approvals), len(prep.calls))
	}
	stored := db.auditEvents("approval.cancel")
	seen := map[any]bool{}
	for _, e := range stored {
		seen[decodedData(t, e.Data)["approval_id"]] = true
	}
	sent, _ := sink.snapshot()
	if len(stored) != 70 || len(seen) != 70 || len(sent) != 70 {
		t.Fatalf("%d cancel rows naming %d approvals, %d sent; want 70 distinct and sent once each", len(stored), len(seen), len(sent))
	}
	for _, id := range ids {
		if db.approvals[id].state != types.ApprovalCancelled {
			t.Fatalf("approval %s is %s, want CANCELLED", id, db.approvals[id].state)
		}
	}
}
