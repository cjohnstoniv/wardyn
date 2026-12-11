// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/cjohnstoniv/wardyn/internal/auth/oidc"
	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// localMCPUsageServer is a server over st that reads SSO session cookies.
func localMCPUsageServer(t *testing.T, st store.Store) *Server {
	t.Helper()
	cfg := baseTestConfig(newHarness(t), st)
	cfg.OIDC = &oidc.Authenticator{}
	return New(cfg)
}

// localMCPUsageStore answers the count GET /site-config/local-mcp-usage reads.
type localMCPUsageStore struct {
	*authzStore
	usage types.LocalMCPUsage
	err   error
}

func (s localMCPUsageStore) LocalMCPUsage(context.Context) (types.LocalMCPUsage, error) {
	return s.usage, s.err
}

// TestLocalMCPUsage_AdminOnly: the count is a super administrator's read, as GET
// /site-config is: a member and a security administrator are refused, an
// administrator is answered the store's counts as the console reads them.
func TestLocalMCPUsage_AdminOnly(t *testing.T) {
	usage := types.LocalMCPUsage{
		Templates:          types.LocalMCPUsageTemplates{Count: 5, Names: []string{"Docs refresh", "Nightly triage", "Weekly notes"}},
		OrgComponents:      5,
		PersonalComponents: 4,
	}
	srv := localMCPUsageServer(t, localMCPUsageStore{authzStore: newAuthzStore(), usage: usage})
	const path = "/api/v1/site-config/local-mcp-usage"

	for name, role := range map[string]string{"member": oidc.RoleUser, "security admin": oidc.RoleSecurityAdmin} {
		cookie := ssoSession(t, "sub-"+strings.ReplaceAll(name, " ", "-"), "x@corp.example", role)
		if w := doSSO(t, srv, http.MethodGet, path, cookie, ""); w.Code != http.StatusForbidden {
			t.Errorf("%s GET %s = %d, want 403: %s", name, path, w.Code, w.Body.String())
		}
	}

	admin := ssoSession(t, "sub-admin", "admin@corp.example", oidc.RoleAdmin)
	w := doSSO(t, srv, http.MethodGet, path, admin, "")
	if w.Code != http.StatusOK {
		t.Fatalf("admin GET %s = %d, want 200: %s", path, w.Code, w.Body.String())
	}
	var got types.LocalMCPUsage
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil || got.Templates.Count != 5 || len(got.Templates.Names) != 3 || got.OrgComponents != 5 || got.PersonalComponents != 4 {
		t.Fatalf("admin GET %s = %s (%v), want the store's counts", path, w.Body.String(), err)
	}
}

// TestLocalMCPUsage_StoreFailureIsA500: a failed count is a server error the
// console shows as "couldn't count"; a store with no reader is a 501.
func TestLocalMCPUsage_StoreFailureIsA500(t *testing.T) {
	admin := ssoSession(t, "sub-admin", "admin@corp.example", oidc.RoleAdmin)
	const path = "/api/v1/site-config/local-mcp-usage"

	failing := localMCPUsageServer(t, localMCPUsageStore{authzStore: newAuthzStore(), err: errors.New("boom")})
	if w := doSSO(t, failing, http.MethodGet, path, admin, ""); w.Code != http.StatusInternalServerError {
		t.Errorf("failing store GET %s = %d, want 500: %s", path, w.Code, w.Body.String())
	}
	plain := localMCPUsageServer(t, newAuthzStore())
	if w := doSSO(t, plain, http.MethodGet, path, admin, ""); w.Code != http.StatusNotImplemented {
		t.Errorf("store without a reader GET %s = %d, want 501: %s", path, w.Code, w.Body.String())
	}
}
