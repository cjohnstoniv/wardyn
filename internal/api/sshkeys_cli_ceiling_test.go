// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/auth/oidc"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// addKeyAs registers the key in body through handleAddSSHKey on a request carrying ctx, the identity a bearer lane
// publishes, and returns the stored row.
func addKeyAs(t *testing.T, srv *Server, st *sshMemStore, ctx context.Context, body string) types.SSHPublicKey {
	t.Helper()
	r := httptest.NewRequest(http.MethodPost, "/api/v1/me/ssh-keys", strings.NewReader(body)).WithContext(ctx)
	w := httptest.NewRecorder()
	srv.handleAddSSHKey(w, r)
	if w.Code != http.StatusCreated {
		t.Fatalf("add = %d, want 201: %s", w.Code, w.Body.String())
	}
	var added types.SSHPublicKey
	if err := json.Unmarshal(w.Body.Bytes(), &added); err != nil {
		t.Fatal(err)
	}
	stored, err := st.GetSSHKeyByFingerprint(t.Context(), added.Fingerprint)
	if err != nil {
		t.Fatal(err)
	}
	return stored
}

// TestSSHKeys_CLIAccessAddIsCapped: an administrator who registers a key with a CLI sign-in's access token, which
// publishes the user role, stores it capped at user, so the next administrator sign-in cannot raise it and the
// gateway refuses it the override. The same person with an ordinary API token and the admin role stores an uncapped
// admin key, as before.
func TestSSHKeys_CLIAccessAddIsCapped(t *testing.T) {
	st := newSSHMemStore()
	srv, h := cappedKeysSSOServer(t, st)

	otherRun := uuid.New()
	st.putRun(types.AgentRun{ID: otherRun, CreatedBy: "bob@example.com", OperatorOwned: true, State: types.RunRunning, SandboxRef: "sbx-bob"})

	// The CLI token's identity as the bearer lane publishes it: the user role whatever the person's role.
	cliCtx := withTokenKind(withHumanIdentity(t.Context(), memberModeAdminSub, memberModeAdminEmail, oidc.RoleUser, types.UserTypeStandard, nil, false), types.APITokenKindCLIAccess)
	cliPriv, cliPub := mustSSHKeypair(t)
	cli := addKeyAs(t, srv, st, cliCtx, addKeyBody(t, cliPub))
	if !cli.Capped || cli.Role != oidc.RoleUser || cli.Principal != memberModeAdminSub {
		t.Errorf("cli key = capped:%v role:%q principal:%q, want capped:true role:user principal:%q", cli.Capped, cli.Role, cli.Principal, memberModeAdminSub)
	}
	if data := auditData(t, lastAuditEvent(t, h.audit.snapshot(), "ssh_key.add")); data["capped"] != true {
		t.Errorf("ssh_key.add datum = %v, want capped:true", data)
	}

	// Control: the same person with an ordinary API token and the admin role stores an uncapped admin key.
	apiCtx := withTokenKind(withHumanIdentity(t.Context(), memberModeAdminSub, memberModeAdminEmail, oidc.RoleAdmin, types.UserTypeStandard, nil, false), types.APITokenKindAPI)
	apiPriv, apiPub := mustSSHKeypair(t)
	api := addKeyAs(t, srv, st, apiCtx, addKeyBody(t, apiPub))
	if api.Capped || api.Role != oidc.RoleAdmin {
		t.Errorf("api key = capped:%v role:%q, want capped:false role:admin", api.Capped, api.Role)
	}
	if data := auditData(t, lastAuditEvent(t, h.audit.snapshot(), "ssh_key.add")); data["capped"] != nil {
		t.Errorf("ssh_key.add datum = %v, want no capped marker on the uncapped key", data)
	}

	// sshMemStore has no RefreshSSHKeyRoles, so the next sign-in's re-stamp is not run; its effect is the row
	// reading admin, which is what the gateway is offered. The capped row must still be refused the override.
	forced := cli
	forced.Role = oidc.RoleAdmin
	st.putKey(forced)
	gw := newSSHTestHarness(t, st, &sshFakeRunner{})

	client, err := sshDial(t, gw, otherRun.String(), apiPriv)
	if err != nil {
		t.Fatalf("control: the uncapped admin key must keep its override: %v", err)
	}
	client.Close()
	if _, err := sshDial(t, gw, otherRun.String(), cliPriv); err == nil {
		t.Fatal("a key registered with a CLI sign-in reached another human's run; the cap must refuse the override")
	}
}
