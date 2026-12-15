// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// rcSeedDecided seeds an already-DECIDED always-scoped egress approval on the
// fixture's run with an explicit DecidedAt — what a live decide() leaves behind,
// and the only field the boot heal can order two verdicts by.
func rcSeedDecided(f *scopeFixture, host string, state types.ApprovalState, decidedAt time.Time) {
	id := uuid.New()
	at := decidedAt
	f.approval.mu.Lock()
	f.approval.byID[id] = types.ApprovalRequest{
		ID: id, RunID: f.runID, Kind: types.ApprovalEgressDomain,
		RequestedScope: json.RawMessage(`{"host":` + strconv.Quote(host) + `}`),
		State:          state, DecisionScope: types.ScopeAlways, DecidedAt: &at,
		RequestedAt: decidedAt.Add(-time.Minute),
	}
	f.approval.mu.Unlock()
}

// TestReconcileAppliesOnlyTheNewestDecisionPerHost pins the fold, not merely the
// order: two `always` verdicts on the SAME host collapse to one write, and the
// one that survives is the one the human made LAST. The reconciled COUNT is
// asserted because ordering alone would still write both — the older verdict
// would land, and for a moment (and in the audit stream) the workspace would
// carry a decision the operator had already replaced.
func TestReconcileAppliesOnlyTheNewestDecisionPerHost(t *testing.T) {
	const host = "registry.npmjs.org"
	older := time.Now().UTC().Add(-2 * time.Hour)
	newer := older.Add(time.Hour)

	for _, tc := range []struct {
		name         string
		olderState   types.ApprovalState
		newerState   types.ApprovalState
		wantApproved bool
	}{
		{"a newer approve beats an older deny", types.ApprovalDenied, types.ApprovalApproved, true},
		{"a newer deny beats an older approve", types.ApprovalApproved, types.ApprovalDenied, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newScopeFixture(t)
			ws := f.seedWorkspace(t, nil, nil)
			rcSeedDecided(f, host, tc.olderState, older)
			rcSeedDecided(f, host, tc.newerState, newer)

			n, err := f.srv.ReconcileWorkspaceEgressDecisions(t.Context())
			if err != nil {
				t.Fatalf("reconcile: %v", err)
			}
			if n != 1 {
				t.Errorf("reconciled %d decisions, want 1: two verdicts on one host are ONE write, the newest", n)
			}
			approved, denied := f.egressLists(t, ws)
			if slices.Contains(approved, host) != tc.wantApproved || slices.Contains(denied, host) == tc.wantApproved {
				t.Fatalf("approved=%v denied=%v, want %q only on the %s list", approved, denied, host,
					map[bool]string{true: "approved", false: "denied"}[tc.wantApproved])
			}
		})
	}
}

// TestReconcileLeavesListsAloneWhenOpposingVerdictsShareATime: an approve and a deny of one host stamped at
// the same instant cannot be ordered, so the workspace's lists stay as they are, whichever list holds the
// host; a strictly newer verdict still decides.
func TestReconcileLeavesListsAloneWhenOpposingVerdictsShareATime(t *testing.T) {
	const host = "registry.npmjs.org"
	at := time.Now().UTC().Add(-2 * time.Hour)

	f := newScopeFixture(t)
	ws := f.seedWorkspace(t, nil, []string{host}) // the host is denied now
	rcSeedDecided(f, host, types.ApprovalApproved, at)
	rcSeedDecided(f, host, types.ApprovalDenied, at)
	n, err := f.srv.ReconcileWorkspaceEgressDecisions(t.Context())
	if err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	approved, denied := f.egressLists(t, ws)
	if n != 0 || slices.Contains(approved, host) || !slices.Contains(denied, host) {
		t.Fatalf("reconciled %d, approved=%v denied=%v; want nothing written and %q still denied", n, approved, denied, host)
	}

	f = newScopeFixture(t)
	ws = f.seedWorkspace(t, nil, nil)
	rcSeedDecided(f, host, types.ApprovalApproved, at)
	rcSeedDecided(f, host, types.ApprovalDenied, at)
	rcSeedDecided(f, host, types.ApprovalApproved, at.Add(time.Hour)) // strictly newer than the tie
	if n, err = f.srv.ReconcileWorkspaceEgressDecisions(t.Context()); err != nil || n != 1 {
		t.Fatalf("reconcile with a newer verdict: %d, %v; want one write", n, err)
	}
	if approved, _ = f.egressLists(t, ws); !slices.Contains(approved, host) {
		t.Errorf("approved=%v, want the strictly newer approve to win", approved)
	}
}

// TestReconcileSkipsDecisionsOlderThanTheOperatorsListEdit is the resurrection
// guard, in BOTH directions the two PUTs undo. The approval row reads
// APPROVED/always (or DENIED/always) forever, so without the EgressEditedAt
// stamp the heal put the operator's removal back at every restart: fail-OPEN for
// the allowlist, and an availability override for the denylist.
//
// Note the stamp is per WORKSPACE, not per list: an operator who restates one
// list suppresses re-applies of decisions older than that moment in both
// directions. That is the rule the undo needs — the operator's most recent word
// about this workspace's egress wins — and the pending-heal it can cost is a
// dropped write-back the operator has since had the lists in front of them for.
func TestReconcileSkipsDecisionsOlderThanTheOperatorsListEdit(t *testing.T) {
	const host = "registry.npmjs.org"
	decided := time.Now().UTC().Add(-time.Hour)

	t.Run("approved-egress PUT removes the host", func(t *testing.T) {
		f := newScopeFixture(t)
		ws := f.seedWorkspace(t, []string{host}, nil)
		rcSeedDecided(f, host, types.ApprovalApproved, decided)
		if _, err := f.store.SetWorkspaceApprovedEgress(t.Context(), ws, nil); err != nil {
			t.Fatalf("undo PUT: %v", err)
		}
		if n, err := f.srv.ReconcileWorkspaceEgressDecisions(t.Context()); err != nil || n != 0 {
			t.Fatalf("reconcile = %d/%v, want 0 decisions re-applied", n, err)
		}
		if approved, _ := f.egressLists(t, ws); slices.Contains(approved, host) {
			t.Fatalf("the removed host came back: approved=%v", approved)
		}
	})

	t.Run("denied-egress PUT removes the host", func(t *testing.T) {
		f := newScopeFixture(t)
		ws := f.seedWorkspace(t, nil, []string{host})
		rcSeedDecided(f, host, types.ApprovalDenied, decided)
		if _, err := f.store.SetWorkspaceDeniedEgress(t.Context(), ws, nil); err != nil {
			t.Fatalf("undo PUT: %v", err)
		}
		if n, err := f.srv.ReconcileWorkspaceEgressDecisions(t.Context()); err != nil || n != 0 {
			t.Fatalf("reconcile = %d/%v, want 0 decisions re-applied", n, err)
		}
		if _, denied := f.egressLists(t, ws); slices.Contains(denied, host) {
			t.Fatalf("the lifted deny came back: denied=%v", denied)
		}
	})
}

// TestReconcileStillHealsDecisionsNewerThanTheListEdit is the other half, and
// the one that keeps D28 closed: the stamp is a floor, not an off switch. A
// verdict made AFTER the operator last touched the lists is exactly the dropped
// write-back the heal exists for, and it must still be recreated.
func TestReconcileStillHealsDecisionsNewerThanTheListEdit(t *testing.T) {
	const host = "registry.npmjs.org"
	f := newScopeFixture(t)
	ws := f.seedWorkspace(t, nil, nil)
	// The operator edits the lists FIRST (stamping "now"), then decides.
	if _, err := f.store.SetWorkspaceApprovedEgress(t.Context(), ws, nil); err != nil {
		t.Fatalf("list edit: %v", err)
	}
	rcSeedDecided(f, host, types.ApprovalApproved, time.Now().UTC().Add(time.Minute))

	n, err := f.srv.ReconcileWorkspaceEgressDecisions(t.Context())
	if err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	if n != 1 {
		t.Fatalf("reconciled %d decisions, want 1: a verdict newer than the list edit is still healed", n)
	}
	if approved, _ := f.egressLists(t, ws); !slices.Contains(approved, host) {
		t.Fatalf("the dropped write-back was not healed: approved=%v", approved)
	}
}

// rcReadStore wraps the fixture store so a test controls what the Nth
// GetWorkspace answers: the heal reads each workspace once in the scan and once
// in its apply loop, and the faults these tests pin live between the two reads.
type rcReadStore struct {
	*authzStore
	reads atomic.Int32
	on    func(n int32, ws types.Workspace, err error) (types.Workspace, error)
}

func (r *rcReadStore) GetWorkspace(ctx context.Context, id uuid.UUID) (types.Workspace, error) {
	ws, err := r.authzStore.GetWorkspace(ctx, id)
	return r.on(r.reads.Add(1), ws, err)
}

// TestReconcileSkipsWhenTheScanCannotReadTheWorkspace covers the fail-closed
// edge end to end: an errored read of the workspace in the scan is not "never
// edited", and the host the operator removed stays removed. The apply loop's
// later read also sees the edit, so this alone does not tell the scan's check
// from the apply loop's; each is a guard for the other.
func TestReconcileSkipsWhenTheScanCannotReadTheWorkspace(t *testing.T) {
	const host = "registry.npmjs.org"
	f := newScopeFixture(t)
	ws := f.seedWorkspace(t, []string{host}, nil)
	rcSeedDecided(f, host, types.ApprovalApproved, time.Now().UTC().Add(-time.Hour))
	if _, err := f.store.SetWorkspaceApprovedEgress(t.Context(), ws, nil); err != nil {
		t.Fatalf("undo PUT: %v", err)
	}
	rs := &rcReadStore{authzStore: f.store, on: func(n int32, w types.Workspace, err error) (types.Workspace, error) {
		if n == 1 {
			return types.Workspace{}, errors.New("transient read failure")
		}
		return w, err
	}}
	f.srv.cfg.Store = rs

	if n, err := f.srv.ReconcileWorkspaceEgressDecisions(t.Context()); err != nil || n != 0 {
		t.Fatalf("reconcile = %d/%v, want 0 re-applied: an unreadable workspace must skip the verdict, not pass it", n, err)
	}
	if approved, _ := f.egressLists(t, ws); slices.Contains(approved, host) {
		t.Fatalf("the removed host came back after a failed scan read: approved=%v", approved)
	}
}

// TestReconcileApplyLoopSkipsAVerdictEditedAfterTheScan pins the apply loop's own
// check: the scan saw a never-edited workspace, the operator's PUT landed before
// the apply loop's read, and that read shows the stamp. The verdict is older than
// it, so it is skipped rather than written over the operator's list.
func TestReconcileApplyLoopSkipsAVerdictEditedAfterTheScan(t *testing.T) {
	const host = "registry.npmjs.org"
	f := newScopeFixture(t)
	ws := f.seedWorkspace(t, nil, nil)
	rcSeedDecided(f, host, types.ApprovalApproved, time.Now().UTC().Add(-time.Hour))
	rs := &rcReadStore{authzStore: f.store, on: func(n int32, w types.Workspace, err error) (types.Workspace, error) {
		if n > 1 {
			at := time.Now().UTC()
			w.EgressEditedAt = &at
		}
		return w, err
	}}
	f.srv.cfg.Store = rs

	if n, err := f.srv.ReconcileWorkspaceEgressDecisions(t.Context()); err != nil || n != 0 {
		t.Fatalf("reconcile = %d/%v, want 0 re-applied: the apply loop's row carries a newer list edit", n, err)
	}
	if approved, _ := f.egressLists(t, ws); slices.Contains(approved, host) {
		t.Fatalf("a verdict older than the list edit was written: approved=%v", approved)
	}
}

// rcRequireEgress marks a host REQUIRED in the workspace's requirements
// contract — the M1 condition the live deny-always path refuses on, reached by a
// requirements PUT, which deliberately does NOT stamp EgressEditedAt.
func rcRequireEgress(f *scopeFixture, wsID uuid.UUID, host string) {
	f.store.mu.Lock()
	defer f.store.mu.Unlock()
	ws := f.store.workspaces[wsID]
	ws.Requirements = map[string]types.WorkspaceRequirement{"egress:" + host: {Level: "required"}}
	f.store.workspaces[wsID] = ws
}

// TestReconcileSkipsAVerdictTheLivePathWouldRefuse pins the parity
// alwaysEgressDecision's doc comment claims: the heal must not write
// something the live API answers 400 for.
//
// The heal replays a verdict recorded at t0 against the workspace as it is at
// BOOT, and the two diverge: mark `egress:<host>` required after an older
// deny-always on that host, and a naive heal re-writes the deny on every
// restart. Its only newer-action guard is EgressEditedAt, which the
// requirements PUT does not stamp — and the M1 guard exists because a deny on
// a required host makes "the workspace declare a need it can never satisfy"
// in every confined replay, re-broken on each boot with nothing saying why.
//
// Both halves are asserted on ONE run: the durable list is untouched AND the
// skip is audited. Auditing is not decoration here — the live twin audits even
// its give-up paths precisely so "how did this host get onto this workspace's
// list" has one answer, and a host that appeared only because a boot replayed a
// months-old verdict was the case that query could not answer.
func TestReconcileSkipsAVerdictTheLivePathWouldRefuse(t *testing.T) {
	const host = "registry.npmjs.org"
	f := newScopeFixture(t)
	wsID := f.seedWorkspace(t, nil, nil)
	rcRequireEgress(f, wsID, host)
	rcSeedDecided(f, host, types.ApprovalDenied, time.Now().UTC())

	before := len(f.audit())
	n, err := f.srv.ReconcileWorkspaceEgressDecisions(t.Context())
	if err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	if n != 0 {
		t.Errorf("reconciled = %d, want 0 — the live decide path answers 400 for this exact write", n)
	}
	if _, denied := f.egressLists(t, wsID); len(denied) != 0 {
		t.Errorf("denied_egress = %v, want empty — the heal wrote a deny that contradicts the workspace's own "+
			"requirements contract, and would do it again on every boot", denied)
	}
	if got := len(f.audit()) - before; got == 0 {
		t.Error("the heal skipped silently — 'why is this host NOT on the list' needs an answer too")
	}
}

// TestReconcileAuditsTheWritesItMakes is the other half: the heal's DURABLE
// writes were recorded nowhere at all, while its live twin audits even the
// paths where it gives up. The source distinguishes the two, because "an
// operator clicked this" and "a restart replayed this" are different facts
// about the same row.
func TestReconcileAuditsTheWritesItMakes(t *testing.T) {
	const host = "registry.npmjs.org"
	f := newScopeFixture(t)
	wsID := f.seedWorkspace(t, nil, nil)
	rcSeedDecided(f, host, types.ApprovalApproved, time.Now().UTC())

	before := len(f.audit())
	if n, err := f.srv.ReconcileWorkspaceEgressDecisions(t.Context()); err != nil || n != 1 {
		t.Fatalf("reconcile = %d, %v; want 1, nil", n, err)
	}
	if approved, _ := f.egressLists(t, wsID); !slices.Contains(approved, host) {
		t.Fatalf("approved_egress = %v, want it to carry %q — the fixture stopped exercising a real write", approved, host)
	}
	var found bool
	for _, ev := range f.audit()[before:] {
		if ev.Action != "workspace.egress.approve" {
			continue
		}
		var d map[string]any
		if err := json.Unmarshal(ev.Data, &d); err != nil {
			t.Fatalf("decode audit data: %v", err)
		}
		if d["source"] == "boot-heal" {
			found = true
		}
	}
	if !found {
		t.Errorf("no workspace.egress.approve row with source=boot-heal; the heal wrote to the workspace and left "+
			"no trace. events=%+v", f.audit()[before:])
	}
}

// TestReconcileIgnoresACancelledVerdict pins the decision B4 made explicitly: a
// CANCELLED approval is treated like an EXPIRED one — there is nothing to
// replay. Both carry the ZERO decision scope, so an `always` row that a run's
// terminal transition cancelled records no human verdict at all; widening a
// workspace's approved_egress from one would durably grant a host off the back
// of an approval nobody answered. The heal's state list is the behaviour, so it
// is pinned rather than left to the reader.
func TestReconcileIgnoresACancelledVerdict(t *testing.T) {
	const host = "registry.npmjs.org"
	f := newScopeFixture(t)
	wsID := f.seedWorkspace(t, nil, nil)
	// Seeded with the ALWAYS scope deliberately: had the run's end written a
	// scope (it does not), this is the row the heal would have replayed.
	rcSeedDecided(f, host, types.ApprovalCancelled, time.Now().UTC())

	n, err := f.srv.ReconcileWorkspaceEgressDecisions(t.Context())
	if err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	if n != 0 {
		t.Errorf("reconciled = %d, want 0 — a cancelled approval is not a decision", n)
	}
	approved, denied := f.egressLists(t, wsID)
	if len(approved) != 0 || len(denied) != 0 {
		t.Errorf("the heal wrote off a CANCELLED approval: approved=%v denied=%v", approved, denied)
	}
}

// A second boot over a list that already holds the verdict writes and audits
// nothing: the first boot's row is the one answer to "how did this get here".
func TestReconcileLeavesAnAlreadyHeldVerdictAlone(t *testing.T) {
	const host = "registry.npmjs.org"
	f := newScopeFixture(t)
	f.seedWorkspace(t, nil, nil)
	rcSeedDecided(f, host, types.ApprovalApproved, time.Now().UTC())
	if n, err := f.srv.ReconcileWorkspaceEgressDecisions(t.Context()); err != nil || n != 1 {
		t.Fatalf("first reconcile = %d, %v; want 1, nil", n, err)
	}
	before := len(f.audit())
	if n, err := f.srv.ReconcileWorkspaceEgressDecisions(t.Context()); err != nil || n != 0 {
		t.Errorf("second reconcile = %d, %v; want 0, nil", n, err)
	}
	if got := len(f.audit()) - before; got != 0 {
		t.Errorf("second reconcile wrote %d audit rows, want none", got)
	}
}

// TestBootHealEgressWriteFailureNamesItsClass: a boot re-apply the store fails leaves one failure row whose detail
// is the class the store's sentinel tells apart, or "Store error" for any other failure, and never the store's
// text, which only the server log keeps.
func TestBootHealEgressWriteFailureNamesItsClass(t *testing.T) {
	const host = "registry.npmjs.org"
	raw := errors.New("write to db.internal:5432 refused")
	for name, c := range map[string]struct {
		err  error
		want string
	}{
		"the list at its cap or edited": {fmt.Errorf("add: %w", store.ErrConflict), writebackAuditEgressRefused},
		"a workspace not there":         {fmt.Errorf("add: %w", store.ErrNotFound), writebackAuditWorkspaceGone},
		"any other store failure":       {raw, writebackAuditStoreError},
	} {
		t.Run(name, func(t *testing.T) {
			logs := captureSlog(t)
			f := newScopeFixture(t)
			f.seedWorkspace(t, nil, nil)
			rcSeedDecided(f, host, types.ApprovalApproved, time.Now().UTC())
			f.srv.cfg.Store = r3bEgressWriteErrStore{authzStore: f.store, err: c.err}

			before := len(f.audit())
			if n, err := f.srv.ReconcileWorkspaceEgressDecisions(t.Context()); err != nil || n != 0 {
				t.Fatalf("reconcile = %d, %v; want 0, nil", n, err)
			}
			var fails []types.AuditEvent
			for _, ev := range f.audit()[before:] {
				if ev.Action == "workspace.egress.approve" && ev.Outcome == "failure" {
					fails = append(fails, ev)
				}
			}
			if len(fails) != 1 {
				t.Fatalf("workspace.egress.approve failure rows = %d, want 1", len(fails))
			}
			if detail := r3bAuditDetail(t, fails[0]); detail != c.want {
				t.Errorf("failure row detail = %q, want %q", detail, c.want)
			}
			if d := string(fails[0].Data); strings.Contains(d, "db.internal") || strings.Contains(d, "add: ") {
				t.Errorf("failure row data = %s, want no store text", d)
			}
			if c.err == raw && !strings.Contains(logs.String(), "db.internal") {
				t.Errorf("log = %q, want the store's error", logs.String())
			}
		})
	}
}
