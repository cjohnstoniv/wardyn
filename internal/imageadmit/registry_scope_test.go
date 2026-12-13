// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package imageadmit

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

// A challenge that asks for more than the pull scope the client computes (here push as well) gets a token request
// for that pull scope alone, whether the credential is a username and password or an identity token, and the
// token is still reused: one token request for two fetches.
func TestChallengeScopeDoesNotWidenTheTokenRequest(t *testing.T) {
	for _, c := range []struct {
		name string
		auth RegistryAuth
	}{
		{name: "basic credential", auth: RegistryAuth{Username: "u", Password: "p"}},
		{name: "identity token", auth: RegistryAuth{IdentityToken: "refresh"}},
		{name: "no credential"},
	} {
		t.Run(c.name, func(t *testing.T) {
			var tokenRequests atomic.Int32
			var scopes atomic.Value
			scopes.Store([]string(nil))
			realm := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				tokenRequests.Add(1)
				_ = r.ParseForm()
				scopes.Store(append(scopes.Load().([]string), r.Form["scope"]...))
				_ = json.NewEncoder(w).Encode(map[string]any{"token": "tok", "expires_in": 300})
			}))
			defer realm.Close()
			reg := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("Authorization") != "Bearer tok" {
					w.Header().Set("WWW-Authenticate", `Bearer realm="https://127.0.0.1:`+port(realm)+`/token",service="reg.test",scope="repository:team/app:pull,push"`)
					w.WriteHeader(http.StatusUnauthorized)
					return
				}
				serveManifest(w, imageBody, ociManifestType, "")
			}))
			defer reg.Close()
			var auth CredentialSource
			if c.auth != (RegistryAuth{}) {
				auth = mapAuth{host(reg): c.auth}
			}
			cl := newTestClient(t, auth, testGuard(), nil, reg, realm)
			for range 2 {
				if _, err := cl.Manifest(context.Background(), mustRef(t, host(reg)+"/team/app:1.0")); err != nil {
					t.Fatal(err)
				}
			}
			if n := tokenRequests.Load(); n != 1 {
				t.Errorf("token requests = %d, want 1: the second fetch must reuse the token", n)
			}
			if got := scopes.Load().([]string); len(got) != 1 || got[0] != "repository:team/app:pull" {
				t.Errorf("the realm was asked for scopes %q, want only repository:team/app:pull", got)
			}
		})
	}
}

type failingAuth struct {
	ok   mapAuth
	fail string
}

func (f failingAuth) Lookup(host string) (RegistryAuth, bool, error) {
	if host == f.fail {
		return RegistryAuth{}, false, errors.New("read auth file: permission denied")
	}
	return f.ok.Lookup(host)
}

// An unreadable auth file on a redirect destination is reported, not turned into an anonymous request.
func TestRedirectDestinationAuthLookupErrorIsReported(t *testing.T) {
	var hits atomic.Int32
	target := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		_, _ = w.Write(layerBytes)
	}))
	defer target.Close()
	var loc atomic.Value
	loc.Store("https://127.0.0.1:" + port(target) + "/blob")
	reg := blobRegistry(&loc)
	defer reg.Close()
	auth := failingAuth{ok: mapAuth{host(reg): {Username: "u", Password: "p"}}, fail: "127.0.0.1:" + port(target)}
	c := newTestClient(t, auth, testGuard(), nil, reg, target)
	_, err := c.Blob(context.Background(), mustRef(t, host(reg)+"/team/app:1.0"), layerDesc())
	if err == nil || !strings.Contains(err.Error(), "read auth file") {
		t.Fatalf("err = %v, want it to name the auth file read", err)
	}
	if hits.Load() != 0 {
		t.Errorf("the destination was asked %d times without its credential", hits.Load())
	}
}
