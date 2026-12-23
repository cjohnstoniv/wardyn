// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"testing"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/store"
)

// consolePortalBody is a console-portal registration (no issuer), pinned to unit when it is not empty.
func consolePortalBody(name, unit string) string {
	m := map[string]any{"name": name, "idp_client_id": name + "-client", "group": "console-users"}
	if unit != "" {
		m["run_in_under"] = unit
	}
	b, _ := json.Marshal(m)
	return string(b)
}

// portalsNamed is how many portal rows carry name.
func (e *regPG) portalsNamed(t *testing.T, name string) int {
	t.Helper()
	var n int
	if err := e.pool.QueryRow(context.Background(), `SELECT count(*) FROM delegates WHERE name = $1`, name).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// consoleChanges is how many console-portal changes are stored, whatever their state.
func (e *regPG) consoleChanges(t *testing.T) int {
	t.Helper()
	var n int
	if err := e.pool.QueryRow(context.Background(), `SELECT count(*) FROM governance_changes WHERE target_kind = $1`, govKindConsolePortal).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// proposeConsole registers a console portal as the first super admin with the switch on and returns the held
// change and the credential the 202 carries.
func (e *regPG) proposeConsole(t *testing.T, name, unit string) (change, cred string) {
	t.Helper()
	t.Setenv(envGovernanceSecondHuman, "true")
	w := doSSO(t, e.h.srv, http.MethodPost, "/api/v1/admin/delegates", e.admin, consolePortalBody(name, unit))
	var got struct {
		Pending struct {
			ID uuid.UUID `json:"id"`
		} `json:"pending_change"`
		Credential string `json:"credential"`
	}
	if w.Code != http.StatusAccepted || json.Unmarshal(w.Body.Bytes(), &got) != nil || got.Credential == "" {
		t.Fatalf("console registration with the switch on = %d %s, want 202 with a credential", w.Code, w.Body.String())
	}
	return got.Pending.ID.String(), got.Credential
}

// With the switch on, a signed-in super admin's console-portal registration is held: no portal and no usable
// credential until a second super admin approves, and the proposer cannot approve it.
func TestConsolePortalRegistration_HeldUntilSecondHumanApproves_PG(t *testing.T) {
	e := newRegPG(t)
	change, cred := e.proposeConsole(t, "held-console", "")
	if n := e.portalsNamed(t, "held-console"); n != 0 {
		t.Errorf("portal rows after the proposal = %d, want 0", n)
	}
	if _, err := e.st.GetDelegateByRaw(context.Background(), cred); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("credential lookup before approval = %v, want store.ErrNotFound", err)
	}
	if w := doSSO(t, e.h.srv, http.MethodPost, "/api/v1/governance/changes/"+change+"/approve", e.admin, `{"reason":"mine"}`); w.Code == http.StatusOK {
		t.Fatalf("the proposer approving = %d, want a refusal", w.Code)
	}
	if n := e.portalsNamed(t, "held-console"); n != 0 || e.changeState(t, change) != "pending" {
		t.Fatalf("after the proposer's refused approval: %d portal rows, state %s; want 0 and pending", n, e.changeState(t, change))
	}
	if w := e.decideHeld(t, change, "approve"); w.Code != http.StatusOK {
		t.Fatalf("second super admin's approval = %d %s, want 200", w.Code, w.Body.String())
	}
	if n := e.portalsNamed(t, "held-console"); n != 1 {
		t.Errorf("portal rows after approval = %d, want 1", n)
	}
	if d, err := e.st.GetDelegateByRaw(context.Background(), cred); err != nil || d.Name != "held-console" || d.Issuer != "" {
		t.Errorf("credential lookup after approval = %+v, %v; want the console portal", d, err)
	}
	if n := len(e.rows("delegate.create")); n != 1 {
		t.Errorf("delegate.create rows = %d, want 1, written at approval", n)
	}
}

// A rejected console-portal registration leaves no portal and its credential resolves to nothing.
func TestConsolePortalRegistration_RejectedLeavesNoPortal_PG(t *testing.T) {
	e := newRegPG(t)
	change, cred := e.proposeConsole(t, "rejected-console", "")
	if w := e.decideHeld(t, change, "reject"); w.Code != http.StatusOK {
		t.Fatalf("rejection = %d %s, want 200", w.Code, w.Body.String())
	}
	if n := e.portalsNamed(t, "rejected-console"); n != 0 {
		t.Errorf("portal rows = %d, want 0", n)
	}
	if _, err := e.st.GetDelegateByRaw(context.Background(), cred); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("credential lookup = %v, want store.ErrNotFound", err)
	}
}

// The pinned unit is read again at approval: one removed while the change waited refuses the decision 409 and
// leaves the change pending with no portal.
func TestConsolePortalRegistration_ApprovalRefusedWhenPinnedUnitGone_PG(t *testing.T) {
	e := newRegPG(t)
	ctx := context.Background()
	unit := uuid.New()
	if _, err := e.pool.Exec(ctx, `INSERT INTO governance_units (id, name, ceiling, limits, created_by) VALUES ($1,$2,'{}','{}','t')`, unit, "console-pin-"+unit.String()); err != nil {
		t.Fatal(err)
	}
	change, _ := e.proposeConsole(t, "pinned-console", unit.String())
	if _, err := e.pool.Exec(ctx, `DELETE FROM governance_units WHERE id = $1`, unit); err != nil {
		t.Fatal(err)
	}
	w := e.decideHeld(t, change, "approve")
	if w.Code != http.StatusConflict || reasonOf(t, w) != reasonDelegateRunInUnderInvalid {
		t.Errorf("approval with the unit gone = %d %s, want 409 %s", w.Code, w.Body.String(), reasonDelegateRunInUnderInvalid)
	}
	if n := e.portalsNamed(t, "pinned-console"); n != 0 || e.changeState(t, change) != "pending" {
		t.Errorf("after the refused approval: %d portal rows, state %s; want 0 and pending", n, e.changeState(t, change))
	}
}

// With the switch off the registration is written at once, as before: 201, no change stored, no bypass row.
func TestConsolePortalRegistration_SwitchOffWritesDirectly_PG(t *testing.T) {
	e := newRegPG(t)
	w := doSSO(t, e.h.srv, http.MethodPost, "/api/v1/admin/delegates", e.admin, consolePortalBody("direct-console", ""))
	if w.Code != http.StatusCreated {
		t.Fatalf("console registration with the switch off = %d %s, want 201", w.Code, w.Body.String())
	}
	if n, c := e.portalsNamed(t, "direct-console"), e.consoleChanges(t); n != 1 || c != 0 {
		t.Errorf("portal rows = %d, console changes = %d; want 1 and 0", n, c)
	}
	if n := len(e.rows("governance.change.bypass")); n != 0 {
		t.Errorf("bypass rows = %d, want 0", n)
	}
}

// The break-glass admin token registers a console portal directly under the switch: 201, nothing held, and one
// governance.change.bypass row naming the console-portal kind.
func TestConsolePortalRegistration_AdminTokenBypassesSecondHuman_PG(t *testing.T) {
	e := newRegPG(t)
	t.Setenv(envGovernanceSecondHuman, "true")
	w := do(t, e.h.srv, http.MethodPost, "/api/v1/admin/delegates", adminToken, consolePortalBody("token-console", ""))
	if w.Code != http.StatusCreated {
		t.Fatalf("admin-token registration = %d %s, want 201", w.Code, w.Body.String())
	}
	if n, c := e.portalsNamed(t, "token-console"), e.consoleChanges(t); n != 1 || c != 0 {
		t.Errorf("portal rows = %d, console changes = %d; want 1 and 0", n, c)
	}
	var kinds []string
	for _, ev := range e.rows("governance.change.bypass") {
		var data struct {
			Kind string `json:"target_kind"`
		}
		_ = json.Unmarshal(ev.Data, &data)
		kinds = append(kinds, data.Kind)
	}
	if len(kinds) != 1 || kinds[0] != govKindConsolePortal {
		t.Errorf("bypass rows name kinds %v, want [%s]", kinds, govKindConsolePortal)
	}
}
