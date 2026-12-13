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

	"github.com/cjohnstoniv/wardyn/internal/db"
	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// lockAwareSiteStore answers a read outside any held lock with before, and one under a lock with the
// embedded store's document: another save landed between the request's decode and the write lock.
type lockAwareSiteStore struct {
	*fakeSiteConfigStore
	before types.SiteConfig
}

func (s lockAwareSiteStore) GetSiteConfig(ctx context.Context) (types.SiteConfig, error) {
	if len(db.HeldLocks(ctx)) == 0 {
		return s.before, nil
	}
	return s.fakeSiteConfigStore.GetSiteConfig(ctx)
}

// lockedReadFailsStore reads the stored document outside a held lock and fails the read under one: the read the
// extra-header rule is decided on.
type lockedReadFailsStore struct{ *fakeSiteConfigStore }

func (s lockedReadFailsStore) GetSiteConfig(ctx context.Context) (types.SiteConfig, error) {
	if len(db.HeldLocks(ctx)) > 0 {
		return types.SiteConfig{}, errors.New("read under the write lock failed")
	}
	return s.fakeSiteConfigStore.GetSiteConfig(ctx)
}

// extraHeaderPutRoutes are the two doors that save model providers: the body each takes for a block.
var extraHeaderPutRoutes = []struct {
	path string
	body func(t *testing.T, block *types.ModelProviders) string
}{
	{"/api/v1/model-providers", func(t *testing.T, block *types.ModelProviders) string {
		return putBodyJSON(t, block)
	}},
	{"/api/v1/site-config", func(t *testing.T, block *types.ModelProviders) string {
		return putBodyJSON(t, types.SiteConfig{ScmHosts: []string{"github.com"}, ModelProviders: block})
	}},
}

func putBodyJSON(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func legacyHeaderBlock(name, value string) *types.ModelProviders {
	return normalizeModelProviders(providerBlock(headerRow(provHdr(name, value))))
}

func putServer(t *testing.T, fake store.Store) *Server {
	t.Helper()
	return New(baseTestConfig(newHarness(t), fake))
}

// A save that leaves a stored provider's extra header alone is not refused for a spelling the current rule
// refuses (Content_Type), on both doors; one that edits that header is.
func TestPutKeepsAStoredLegacyExtraHeader(t *testing.T) {
	for _, route := range extraHeaderPutRoutes {
		t.Run(route.path, func(t *testing.T) {
			stored := types.SiteConfig{ModelProviders: legacyHeaderBlock("Content_Type", "text/plain")}

			// (a) the headers are as stored; the provider is renamed.
			fake := &fakeSiteConfigStore{cfg: stored}
			renamed := legacyHeaderBlock("Content_Type", "text/plain")
			renamed.Providers[0].Name = "Renamed"
			if w := do(t, putServer(t, fake), http.MethodPut, route.path, adminToken, route.body(t, renamed)); w.Code != http.StatusOK {
				t.Fatalf("an unrelated save = %d, want 200; body=%s", w.Code, w.Body.String())
			}

			// (b) the headers are edited.
			fake = &fakeSiteConfigStore{cfg: stored}
			w := do(t, putServer(t, fake), http.MethodPut, route.path, adminToken, route.body(t, legacyHeaderBlock("Content_Type", "text/html")))
			if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "Content_type") {
				t.Fatalf("an edited Content_Type header = %d, want 400 naming it; body=%s", w.Code, w.Body.String())
			}
		})
	}
}

// Whether a header is unchanged is decided against the document read under the write lock: when another
// save removed the legacy extra after this request's body was checked, a save that still carries it is
// refused. A read outside the lock sees the older document here, so a decision made on it would let it in.
func TestPutDecidesStoredExtraHeadersUnderTheWriteLock(t *testing.T) {
	for _, route := range extraHeaderPutRoutes {
		t.Run(route.path, func(t *testing.T) {
			older := types.SiteConfig{ModelProviders: legacyHeaderBlock("Content_Type", "text/plain")}
			current := types.SiteConfig{ModelProviders: legacyHeaderBlock("X-Team", "platform")}
			fake := lockAwareSiteStore{fakeSiteConfigStore: &fakeSiteConfigStore{cfg: current}, before: older}
			body := route.body(t, legacyHeaderBlock("Content_Type", "text/plain"))
			w := do(t, putServer(t, fake), http.MethodPut, route.path, adminToken, body)
			if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "Content_type") {
				t.Fatalf("a save carrying a legacy extra the store no longer holds = %d, want 400 naming it; body=%s", w.Code, w.Body.String())
			}
		})
	}
}

// When the read under the write lock fails, the save answers 500 and writes nothing, on both doors: the header
// decision is never made on an older read, even for a body that leaves a stored legacy header as it is.
func TestPutRefusesWhenTheLockedReadFails(t *testing.T) {
	for _, route := range extraHeaderPutRoutes {
		t.Run(route.path, func(t *testing.T) {
			inner := &fakeSiteConfigStore{cfg: types.SiteConfig{ModelProviders: legacyHeaderBlock("Content_Type", "text/plain")}}
			w := do(t, putServer(t, lockedReadFailsStore{inner}), http.MethodPut, route.path, adminToken, route.body(t, legacyHeaderBlock("Content_Type", "text/plain")))
			if w.Code != http.StatusInternalServerError {
				t.Fatalf("a failed read under the write lock = %d, want 500; body=%s", w.Code, w.Body.String())
			}
			if inner.putSeen != nil {
				t.Errorf("a save whose locked read failed reached the store: %+v", inner.putSeen)
			}
		})
	}
}

// A header name is judged as the admin wrote it, on both doors: the stored name is in canonical case, which
// would join the words of X-DbPassword, so the credential-word rule runs on the name as received.
func TestPutReadsExtraHeaderNamesAsWritten(t *testing.T) {
	refused := []string{"X-DbPassword", "X-UserToken", "X-APIToken", "X-MyKey", "X-SessionCookie", "X-BasicAuth", "X-Password",
		"X-Key2", "X-2Key", "X-Api2Key", "X-OAuth2Token", "X-APIKEYS", "X-Authtokens",
		"X-Authorization", "Cf-Aig-Authorization", "X-Upstream-Authorization", "X-Authentication", "X-Authenticate", "X-Oauth-Code",
		"x-dbpassword", "x-usertoken", "x-authkey", "x-accesskey", "X-PortKey-Provider", "X-Dbpasswd",
		"X-PasswdHash", "X-DbPasswdB64"}
	accepted := []string{"X-Monkey", "X-Keyring", "X-Tokenizer-Version", "X-Portkey-Provider", "X-Monkey2", "X-Tokenizer-V2",
		"X-Author", "X-Authority-Id", "X-Turkey", "X-Stack-Eyes", "x-portkey-provider"}
	for _, route := range extraHeaderPutRoutes {
		for _, tc := range []struct {
			names []string
			code  int
		}{{refused, http.StatusBadRequest}, {accepted, http.StatusOK}} {
			for _, name := range tc.names {
				t.Run(route.path+name, func(t *testing.T) {
					fake := &fakeSiteConfigStore{cfg: types.SiteConfig{ModelProviders: legacyHeaderBlock("X-Team", "platform")}}
					w := do(t, putServer(t, fake), http.MethodPut, route.path, adminToken, route.body(t, providerBlock(headerRow(provHdr(name, "v")))))
					if w.Code != tc.code {
						t.Fatalf("a save with header %q = %d, want %d; body=%s", name, w.Code, tc.code, w.Body.String())
					}
					if tc.code == http.StatusBadRequest && !strings.Contains(w.Body.String(), "reads as a credential") {
						t.Errorf("the refusal of %q does not say it reads as a credential: %s", name, w.Body.String())
					}
				})
			}
		}
	}
}
