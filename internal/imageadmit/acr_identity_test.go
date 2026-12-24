// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package imageadmit

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cjohnstoniv/wardyn/internal/entra"
)

func fakeJWT(name string, exp time.Time) string {
	claims := base64.RawURLEncoding.EncodeToString([]byte(fmt.Sprintf(`{"exp":%d,"n":%q}`, exp.Unix(), name)))
	return "eyJhbGciOiJub25lIn0." + claims + ".sig"
}

const (
	acrRepo        = "team/proxy"
	entraToken     = "entra-access-token-secret"
	federatedToken = "projected-service-account-token"
)

// acrFake is an Entra token endpoint and an Azure Container Registry that reads team/proxy only with a token
// minted from that Entra token, counting each exchange.
type acrFake struct {
	entra, acr                *httptest.Server
	entraCalls, exchanges     atomic.Int32
	tokenCalls, otherRepoHits atomic.Int32
	refresh, access           string
	// realm overrides the challenge's realm; redirect makes /oauth2/exchange answer 307 to it; tokenStatus
	// makes /oauth2/token fail with that status and a body echoing the refresh token.
	realm, redirect string
	tokenStatus     int
	// manifestRedirect makes a manifest GET of team/proxy answer 307 to that path on the same registry: before
	// the identity's token is sent when redirectFirst, else once it is.
	manifestRedirect string
	redirectFirst    bool
	otherRepoBearer  atomic.Int32
	// staticAccess is what /oauth2/token answers a static identitytoken (staticIdentityToken) with; the
	// manifest takes it too. lastBearer is the token the last manifest read was served for.
	staticAccess string
	lastBearer   atomic.Value
	// grantedAt refuses every manifest read until that many exchanges have run: the identity's pull role is
	// granted after the earlier ones.
	grantedAt int32
	// extra maps another repository the fake serves to the access token it takes (set with serveRepo).
	extraMu sync.Mutex
	extra   map[string]string
}

// serveRepo makes the fake serve repo, answering a pull token for its scope and taking only that token.
func (f *acrFake) serveRepo(repo, token string) {
	f.extraMu.Lock()
	defer f.extraMu.Unlock()
	if f.extra == nil {
		f.extra = map[string]string{}
	}
	f.extra[repo] = token
}

// extraToken is the access token of the extra repository that scope (or a /v2/ path) names.
func (f *acrFake) extraToken(name string) (string, bool) {
	f.extraMu.Lock()
	defer f.extraMu.Unlock()
	for repo, tok := range f.extra {
		if name == "repository:"+repo+":pull" || strings.HasPrefix(name, "/v2/"+repo+"/") {
			return tok, true
		}
	}
	return "", false
}

const staticIdentityToken = "static-identity-token"

func newACRFake(t *testing.T) *acrFake {
	t.Helper()
	f := &acrFake{refresh: fakeJWT("refresh", time.Now().Add(3*time.Hour)), access: fakeJWT("access", time.Now().Add(time.Hour))}
	f.entra = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.entraCalls.Add(1)
		_ = r.ParseForm()
		if r.URL.Path != "/tenant-1/oauth2/v2.0/token" || r.PostForm.Get("client_assertion") != federatedToken ||
			r.PostForm.Get("scope") != ACRScope || r.PostForm.Get("client_id") != "client-1" {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":"invalid_request"}`))
			return
		}
		_, _ = w.Write([]byte(`{"access_token":"` + entraToken + `","expires_in":3600}`))
	}))
	t.Cleanup(f.entra.Close)
	f.acr = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		switch {
		case r.URL.Path == "/oauth2/exchange":
			f.exchanges.Add(1)
			if f.redirect != "" {
				http.Redirect(w, r, f.redirect, http.StatusTemporaryRedirect)
				return
			}
			if r.PostForm.Get("grant_type") != "access_token" || r.PostForm.Get("access_token") != entraToken ||
				r.PostForm.Get("service") != host(f.acr) || r.PostForm.Get("tenant") != "tenant-1" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			_, _ = w.Write([]byte(`{"refresh_token":"` + f.refresh + `"}`))
		case r.URL.Path == "/oauth2/token" && r.PostForm.Get("refresh_token") == staticIdentityToken:
			_, _ = w.Write([]byte(`{"access_token":"` + f.staticAccess + `"}`))
		case r.URL.Path == "/oauth2/token" && r.PostForm.Get("refresh_token") == f.refresh && f.hasExtra(r.PostForm.Get("scope")):
			f.tokenCalls.Add(1)
			tok, _ := f.extraToken(r.PostForm.Get("scope"))
			_, _ = w.Write([]byte(`{"access_token":"` + tok + `"}`))
		case r.URL.Path == "/oauth2/token":
			f.tokenCalls.Add(1)
			if f.tokenStatus != 0 {
				w.WriteHeader(f.tokenStatus)
				_, _ = w.Write([]byte(`{"errors":"bad refresh token ` + r.PostForm.Get("refresh_token") + `"}`))
				return
			}
			if r.PostForm.Get("refresh_token") != f.refresh || r.PostForm.Get("scope") != "repository:"+acrRepo+":pull" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			_, _ = w.Write([]byte(`{"access_token":"` + f.access + `"}`))
		case strings.HasPrefix(r.URL.Path, "/v2/"+acrRepo+"/"):
			if f.manifestRedirect != "" && (f.redirectFirst || r.Header.Get("Authorization") == "Bearer "+f.access) {
				http.Redirect(w, r, f.manifestRedirect, http.StatusTemporaryRedirect)
				return
			}
			bearer := r.Header.Get("Authorization")
			if bearer != "Bearer "+f.access && (f.staticAccess == "" || bearer != "Bearer "+f.staticAccess) ||
				f.exchanges.Load() < f.grantedAt {
				realm := cmpOr(f.realm, "https://"+host(f.acr)+"/oauth2/token")
				w.Header().Set("Www-Authenticate", `Bearer realm="`+realm+`",service="`+host(f.acr)+`",scope="repository:*:*"`)
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			f.lastBearer.Store(strings.TrimPrefix(bearer, "Bearer "))
			serveManifest(w, imageBody, ociManifestType, "")
		case f.hasExtra(r.URL.Path):
			tok, _ := f.extraToken(r.URL.Path)
			if r.Header.Get("Authorization") != "Bearer "+tok {
				w.Header().Set("Www-Authenticate", `Bearer realm="https://`+host(f.acr)+`/oauth2/token",service="`+host(f.acr)+`"`)
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			serveManifest(w, imageBody, ociManifestType, "")
		default:
			f.otherRepoHits.Add(1)
			if strings.HasPrefix(r.Header.Get("Authorization"), "Bearer ") {
				f.otherRepoBearer.Add(1)
			}
			w.Header().Set("Www-Authenticate", `Bearer realm="https://`+host(f.acr)+`/oauth2/token",service="`+host(f.acr)+`"`)
			w.WriteHeader(http.StatusUnauthorized)
		}
	}))
	t.Cleanup(f.acr.Close)
	return f
}

func (f *acrFake) hasExtra(name string) bool { _, ok := f.extraToken(name); return ok }

func cmpOr(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

// identity serves the fake's team/proxy with an Entra exchange of the projected token, as wardynd wires it.
func (f *acrFake) identity(file CredentialSource) *ACRIdentity {
	authority, _ := url.Parse(f.entra.URL)
	return &ACRIdentity{file: file, host: host(f.acr), repo: acrRepo, tenant: "tenant-1", now: time.Now,
		entra: func(ctx context.Context) (string, time.Duration, error) {
			return entra.Exchange(ctx, f.entra.Client(), authority, "tenant-1", "client-1", ACRScope, federatedToken)
		}}
}

func (f *acrFake) manifest(t *testing.T, auth CredentialSource, repo string) error {
	t.Helper()
	c := newTestClient(t, auth, testGuard(), nil, f.acr)
	_, err := c.Manifest(context.Background(), mustRef(t, host(f.acr)+"/"+repo+"@"+sum(imageBody)))
	return err
}

// noSecret fails when err's text carries any token the exchange handled.
func (f *acrFake) noSecret(t *testing.T, name string, err error) {
	t.Helper()
	for _, secret := range []string{entraToken, federatedToken, f.refresh, f.access} {
		if err != nil && strings.Contains(err.Error(), secret) {
			t.Errorf("%s: the error carries a token: %v", name, err)
		}
	}
}

func TestACRIdentityReadsTheProofRepository(t *testing.T) {
	f := newACRFake(t)
	err := f.manifest(t, mapAuth{}, acrRepo)
	var un *Unavailable
	if !errors.As(err, &un) || un.Cause != CauseUnauthorized || un.HasCredential {
		t.Fatalf("without the identity: %v, want a 401 with no credential configured", err)
	}
	f = newACRFake(t)
	if err := f.manifest(t, f.identity(mapAuth{}), acrRepo); err != nil {
		t.Fatalf("with the identity: %v", err)
	}
	if f.entraCalls.Load() != 1 || f.exchanges.Load() != 1 || f.tokenCalls.Load() != 1 {
		t.Errorf("entra %d, exchange %d, token %d calls; want one each", f.entraCalls.Load(), f.exchanges.Load(), f.tokenCalls.Load())
	}
}

// Another repository on the same registry, and another registry, are never read with the identity.
func TestACRIdentityServesOneRepository(t *testing.T) {
	f := newACRFake(t)
	err := f.manifest(t, f.identity(mapAuth{}), "team/other")
	var un *Unavailable
	if !errors.As(err, &un) || un.Cause != CauseUnauthorized || un.HasCredential {
		t.Fatalf("another repository: %v, want a 401 with no credential", err)
	}
	if f.entraCalls.Load()+f.exchanges.Load() != 0 || f.otherRepoHits.Load() == 0 {
		t.Errorf("the identity was used for another repository (entra %d, exchange %d)", f.entraCalls.Load(), f.exchanges.Load())
	}
	id := f.identity(mapAuth{})
	if id.serves("other.azurecr.io", acrRepo) || id.serves(host(f.acr), "team/other") || !id.serves(host(f.acr), acrRepo) {
		t.Error("serves answers for something other than the one host and repository")
	}
}

// A realm on another host, and a redirect from the registry's token service, are refused before the identity's
// token goes anywhere.
func TestACRIdentityRefusesAForeignRealmOrARedirect(t *testing.T) {
	f := newACRFake(t)
	f.realm = "https://auth.example.net/oauth2/token"
	err := f.manifest(t, f.identity(mapAuth{}), acrRepo)
	var un *Unavailable
	if !errors.As(err, &un) || un.Cause != CauseRefused || !errors.Is(err, ErrRefusedTarget) {
		t.Fatalf("foreign realm: %v, want refused", err)
	}
	if f.entraCalls.Load() != 0 {
		t.Error("the identity was exchanged for a foreign realm")
	}

	f = newACRFake(t)
	var landed atomic.Int32
	elsewhere := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { landed.Add(1) }))
	defer elsewhere.Close()
	f.redirect = elsewhere.URL + "/steal"
	err = f.manifest(t, f.identity(mapAuth{}), acrRepo)
	if !errors.As(err, &un) || un.Cause != CauseRefused {
		t.Fatalf("redirect: %v, want refused", err)
	}
	if landed.Load() != 0 {
		t.Error("the exchange followed the redirect")
	}
	f.noSecret(t, "redirect", err)
}

// A manifest read of the served repository follows no redirect, the first challenge's or one after the identity's
// token was sent: a same-origin 307 to another repository would otherwise carry the token there.
func TestACRIdentityManifestReadFollowsNoRedirect(t *testing.T) {
	for _, first := range []bool{true, false} {
		f := newACRFake(t)
		f.manifestRedirect, f.redirectFirst = "/v2/team/other/manifests/"+sum(imageBody), first
		err := f.manifest(t, f.identity(mapAuth{}), acrRepo)
		var un *Unavailable
		if !errors.As(err, &un) || un.Cause != CauseRefused || !errors.Is(err, ErrRefusedTarget) ||
			un.Err == nil || !strings.Contains(un.Err.Error(), "redirected a read made with the workload identity") {
			t.Fatalf("redirect (first %v): %v, want refused as a redirected workload identity read", first, err)
		}
		if f.otherRepoHits.Load() != 0 || f.otherRepoBearer.Load() != 0 {
			t.Errorf("redirect (first %v): followed to another repository (%d hits, %d with a bearer)", first, f.otherRepoHits.Load(), f.otherRepoBearer.Load())
		}
		if first && f.entraCalls.Load() != 0 {
			t.Errorf("redirect before the challenge: the identity was exchanged")
		}
		f.noSecret(t, "manifest redirect", err)
	}
}

// A static credential in the auth file for the host wins, and when the registry rejects it the identity is not
// tried.
func TestACRIdentityNeverRetriesARejectedStaticCredential(t *testing.T) {
	f := newACRFake(t)
	err := f.manifest(t, f.identity(mapAuth{host(f.acr): {Username: "u", Password: "wrong"}}), acrRepo)
	if err == nil {
		t.Fatal("a rejected static credential read the manifest")
	}
	if f.entraCalls.Load()+f.exchanges.Load() != 0 {
		t.Errorf("the identity was tried after the static credential (entra %d, exchange %d)", f.entraCalls.Load(), f.exchanges.Load())
	}
}

// Each token is used until near its expiry, then replaced: the access token first, then the registry's refresh
// token, then the Entra token.
func TestACRIdentityRefreshesNearExpiry(t *testing.T) {
	f := newACRFake(t)
	now := time.Now()
	id := f.identity(mapAuth{})
	id.now = func() time.Time { return now }
	f.access = fakeJWT("access", now.Add(time.Hour))
	f.refresh = fakeJWT("refresh", now.Add(3*time.Hour))
	c := newTestClient(t, id, testGuard(), nil, f.acr)
	hc := *c.hc
	hc.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	calls := func() [3]int32 { return [3]int32{f.entraCalls.Load(), f.exchanges.Load(), f.tokenCalls.Load()} }
	for _, step := range []struct {
		advance time.Duration
		want    [3]int32
	}{
		{0, [3]int32{1, 1, 1}},
		{30 * time.Minute, [3]int32{1, 1, 1}}, // every token still fresh
		{56 * time.Minute, [3]int32{1, 1, 2}}, // the access token is within 5 minutes of expiry
		{56 * time.Minute, [3]int32{1, 1, 3}}, // the refresh token (3 h) is still fresh: no new exchange
		{40 * time.Minute, [3]int32{2, 2, 4}}, // the refresh token is near expiry: Entra, exchange and token again
	} {
		now = now.Add(step.advance)
		if _, _, err := id.repositoryToken(context.Background(), &hc, host(f.acr), acrRepo); err != nil {
			t.Fatalf("+%s: %v", step.advance, err)
		}
		if got := calls(); got != step.want {
			t.Errorf("+%s: entra/exchange/token calls %v, want %v", step.advance, got, step.want)
		}
	}
}

// Through RegistryClient's reads: a pull token is used only to its own exp, never moved later. One that expires
// in 30 s is replaced 15 s on; one already expired when minted is never reused.
func TestACRIdentityHonoursTheTokenExpiry(t *testing.T) {
	now := time.Now()
	ref := func(f *acrFake) Ref { return mustRef(t, host(f.acr)+"/"+acrRepo+"@"+sum(imageBody)) }

	f := newACRFake(t)
	f.access = fakeJWT("access", now.Add(30*time.Second))
	id := f.identity(mapAuth{})
	id.now = func() time.Time { return now }
	if _, err := newTestClient(t, id, testGuard(), nil, f.acr).Manifest(context.Background(), ref(f)); err != nil {
		t.Fatal(err)
	}
	id.now = func() time.Time { return now.Add(20 * time.Second) }
	if _, err := newTestClient(t, id, testGuard(), nil, f.acr).Manifest(context.Background(), ref(f)); err != nil {
		t.Fatal(err)
	}
	if got := f.tokenCalls.Load(); got != 2 {
		t.Errorf("a token 10 s from its exp: %d token calls, want 2 (replaced, not kept to a later time)", got)
	}

	f = newACRFake(t)
	f.access = fakeJWT("access", now.Add(-time.Minute))
	c := newTestClient(t, f.identity(mapAuth{}), testGuard(), nil, f.acr)
	for i := 0; i < 2; i++ {
		if _, err := c.Manifest(context.Background(), ref(f)); err != nil {
			t.Fatal(err)
		}
	}
	if got := f.tokenCalls.Load(); got != 2 {
		t.Errorf("a token expired when minted: %d token calls, want 2 (never reused)", got)
	}
	if exp, ok := jwtExpiry(f.access); !ok || !exp.Before(now) {
		t.Errorf("jwtExpiry moved an expired exp: %v %v", exp, ok)
	}
	if _, ok := jwtExpiry("opaque-token"); ok || !tokenExpiry("opaque-token", now).Equal(now.Add(opaqueTokenLife)) {
		t.Error("an opaque token does not get the fallback life")
	}
}

// A cached token the registry rejects before its exp is forgotten and renewed once, through the refresh token.
func TestACRIdentityRenewsATokenTheRegistryRejects(t *testing.T) {
	f := newACRFake(t)
	c := newTestClient(t, f.identity(mapAuth{}), testGuard(), nil, f.acr)
	r := mustRef(t, host(f.acr)+"/"+acrRepo+"@"+sum(imageBody))
	if _, err := c.Manifest(context.Background(), r); err != nil {
		t.Fatal(err)
	}
	f.access = fakeJWT("rotated", time.Now().Add(time.Hour)) // the registry now takes only the new token
	if _, err := c.Manifest(context.Background(), r); err != nil {
		t.Fatalf("after the registry rejected the cached token: %v", err)
	}
	if f.exchanges.Load() != 1 || f.tokenCalls.Load() != 2 {
		t.Errorf("exchange %d, token %d calls; want 1 and 2", f.exchanges.Load(), f.tokenCalls.Load())
	}
}

// Each read chooses its credential from the auth file as it is then: a static entry for the registry (here an
// identitytoken one) wins, and the identity, whose settings would fail, is never asked; once the entry is gone the
// identity reads, with no new client; once it is back the static credential reads again. Neither source's cached
// bearer is ever sent for the other.
func TestACRIdentityIsChosenOnEachRead(t *testing.T) {
	f := newACRFake(t)
	f.staticAccess = fakeJWT("static", time.Now().Add(time.Hour))
	auth := mapAuth{host(f.acr): {IdentityToken: staticIdentityToken}}
	id := f.identity(auth)
	broken := true
	entraOK := id.entra
	id.entra = func(ctx context.Context) (string, time.Duration, error) {
		if broken {
			return "", 0, errors.New("the tenant is not a tenant id")
		}
		return entraOK(ctx)
	}
	c := newTestClient(t, id, testGuard(), nil, f.acr)
	r := mustRef(t, host(f.acr)+"/"+acrRepo+"@"+sum(imageBody))
	read := func(step, want string) {
		t.Helper()
		if _, err := c.Manifest(context.Background(), r); err != nil {
			t.Fatalf("%s: %v", step, err)
		}
		if got, _ := f.lastBearer.Load().(string); got != want {
			t.Errorf("%s: read with %q, want %q", step, got, want)
		}
	}
	read("an identitytoken entry, broken identity settings", f.staticAccess)
	if f.entraCalls.Load()+f.exchanges.Load() != 0 {
		t.Error("the identity was asked while a static entry was present")
	}
	delete(auth, host(f.acr))
	broken = false
	read("the entry removed", f.access)
	if f.entraCalls.Load() != 1 || f.exchanges.Load() != 1 {
		t.Errorf("entra %d, exchange %d; want one each", f.entraCalls.Load(), f.exchanges.Load())
	}
	auth[host(f.acr)] = RegistryAuth{IdentityToken: staticIdentityToken}
	read("the entry back", f.staticAccess)
	delete(auth, host(f.acr))
	read("the entry gone again", f.access)
	if f.exchanges.Load() != 1 {
		t.Errorf("exchange %d, want the identity's cached token reused", f.exchanges.Load())
	}
}

// When the token just minted for the retry is refused too, the next read exchanges the identity again, so a pull
// role granted between the two reads is used without a new client.
func TestACRIdentityExchangesAgainAfterARefusedRetry(t *testing.T) {
	f := newACRFake(t)
	f.grantedAt = 2
	c := newTestClient(t, f.identity(mapAuth{}), testGuard(), nil, f.acr)
	r := mustRef(t, host(f.acr)+"/"+acrRepo+"@"+sum(imageBody))
	_, err := c.Manifest(context.Background(), r)
	var un *Unavailable
	if !errors.As(err, &un) || un.Cause != CauseUnauthorized {
		t.Fatalf("before the role: %v, want unauthorized", err)
	}
	if _, err := c.Manifest(context.Background(), r); err != nil {
		t.Fatalf("after the role: %v", err)
	}
	if f.exchanges.Load() != 2 {
		t.Errorf("%d exchanges, want 2 (the refused refresh token not reused)", f.exchanges.Load())
	}
}

// No error the identity's path returns carries a token, whatever the registry or Entra answers.
func TestACRIdentityErrorsCarryNoToken(t *testing.T) {
	f := newACRFake(t)
	f.tokenStatus = http.StatusInternalServerError
	err := f.manifest(t, f.identity(mapAuth{}), acrRepo)
	if err == nil {
		t.Fatal("a failing token service read the manifest")
	}
	f.noSecret(t, "token service 500", err)

	f = newACRFake(t)
	id := f.identity(mapAuth{})
	id.entra = func(ctx context.Context) (string, time.Duration, error) {
		authority, _ := url.Parse(f.entra.URL)
		return entra.Exchange(ctx, f.entra.Client(), authority, "tenant-1", "client-1", ACRScope, "wrong-"+federatedToken)
	}
	err = f.manifest(t, id, acrRepo)
	var un *Unavailable
	if !errors.As(err, &un) || un.Cause != CauseIdentity || !un.Identity || !strings.Contains(err.Error(), "400 (invalid_request)") {
		t.Fatalf("Entra refusal: %v", err)
	}
	f.noSecret(t, "Entra refusal", err)
	if strings.Contains(err.Error(), "wrong-"+federatedToken) {
		t.Error("the error carries the projected token")
	}
}

func TestNewACRIdentityTakesAzureContainerRegistryOnly(t *testing.T) {
	digest := "@sha256:" + strings.Repeat("a", 64)
	for image, want := range map[string]bool{
		"wardynmirror.azurecr.io/wardyn/wardyn-proxy" + digest:       true,
		"wardynmirror.azurecr.io/wardyn/wardyn-proxy:1.0":            true,
		"wardynmirror.azurecr.io:5000/wardyn/wardyn-proxy" + digest:  false,
		"a.b.azurecr.io/wardyn/wardyn-proxy" + digest:                false,
		"azurecr.io/wardyn/wardyn-proxy" + digest:                    false,
		"registry.corp.example/wardyn/wardyn-proxy" + digest:         false,
		"wardynmirror.azurecr.io.evil.example/wardyn/proxy" + digest: false,
		"ghcr.io/cjohnstoniv/wardyn-proxy" + digest:                  false,
	} {
		id, ok := NewACRIdentity(mapAuth{}, image, "t", nil)
		if ok != want {
			t.Errorf("%s: served = %v, want %v", image, ok, want)
		}
		if ok && (id.repo != "wardyn/wardyn-proxy" || !strings.HasSuffix(id.host, ".azurecr.io")) {
			t.Errorf("%s: host %q repo %q", image, id.host, id.repo)
		}
	}
}

// flipSource is an inert credential source that also mints identity tokens: its first Lookup answers first,
// every later one answers then (a Username "" is no entry); repositoryToken counts and returns a fixed token.
type flipSource struct {
	host, repo  string
	first, then RegistryAuth
	lookups     atomic.Int32
	mints       atomic.Int32
}

func (f *flipSource) Lookup(string) (RegistryAuth, bool, error) {
	a := f.then
	if f.lookups.Add(1) == 1 {
		a = f.first
	}
	return a, a.Username != "", nil
}

func (f *flipSource) serves(h, r string) bool { return h == f.host && r == f.repo }

func (f *flipSource) repositoryToken(context.Context, *http.Client, string, string) (string, time.Time, error) {
	f.mints.Add(1)
	return "identity-token", time.Now().Add(time.Minute), nil
}

func (f *flipSource) invalidate(string, bool) {}

// A read chooses its credential once: when the auth file changes between its first request and the challenge,
// in either direction, the read keeps its first choice through the challenge and the retry. A static read
// never mints an identity token, and an identity read never asks the realm with the static credential or
// caches a static bearer under the identity's key.
func TestReadKeepsOneCredentialChoice(t *testing.T) {
	for _, tc := range []struct {
		name           string
		first, then    RegistryAuth
		wantBearer     string
		mints, realmed int32
	}{
		{"static, then no entry", RegistryAuth{Username: "u", Password: "p"}, RegistryAuth{}, "static-bearer", 0, 1},
		{"no entry, then static", RegistryAuth{}, RegistryAuth{Username: "u", Password: "p"}, "identity-token", 1, 0},
	} {
		var realmHits atomic.Int32
		var served atomic.Value
		var srv *httptest.Server
		srv = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/token" {
				realmHits.Add(1)
				_, _ = w.Write([]byte(`{"token":"static-bearer"}`))
				return
			}
			if b := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "); b == "static-bearer" || b == "identity-token" {
				served.Store(b)
				serveManifest(w, imageBody, ociManifestType, "")
				return
			}
			w.Header().Set("Www-Authenticate", `Bearer realm="https://`+host(srv)+`/token",service="`+host(srv)+`"`)
			w.WriteHeader(http.StatusUnauthorized)
		}))
		src := &flipSource{host: host(srv), repo: acrRepo, first: tc.first, then: tc.then}
		c := newTestClient(t, src, testGuard(), nil, srv)
		_, err := c.Manifest(context.Background(), mustRef(t, host(srv)+"/"+acrRepo+"@"+sum(imageBody)))
		srv.Close()
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		if got, _ := served.Load().(string); got != tc.wantBearer || src.mints.Load() != tc.mints || realmHits.Load() != tc.realmed {
			t.Errorf("%s: served %q, %d mints, %d realm requests; want %q, %d, %d", tc.name, got, src.mints.Load(), realmHits.Load(),
				tc.wantBearer, tc.mints, tc.realmed)
		}
		for k, v := range c.tokens {
			if strings.HasPrefix(k, "identity|") != (v.header == "Bearer identity-token") {
				t.Errorf("%s: cache key %q holds %q", tc.name, k, v.header)
			}
		}
	}
}

type hostTransport func(*http.Request) *http.Response

func (f hostTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r), nil }

// A blob read with the identity follows one redirect to the hosts Azure serves blobs from, without the token; a
// second hop, any other host and a redirected manifest read are refused before the host is asked.
func TestACRIdentityBlobReadFollowsOnlyTheDownloadHost(t *testing.T) {
	const reg = "myreg.azurecr.io"
	blob := []byte("signature payload")
	for _, tc := range []struct {
		name, to string
		manifest bool
		want     bool
	}{
		{"storage account", "https://acct1.blob.core.windows.net/c/d?sig=x", false, true},
		{"dedicated data endpoint", "https://myreg.eastus2.data.azurecr.io/d", false, true},
		{"another registry's data endpoint", "https://other.eastus2.data.azurecr.io/d", false, false},
		{"another host", "https://cdn.example.net/d", false, false},
		{"a look-alike host", "https://acct1.blob.core.windows.net.example.net/d", false, false},
		{"another port", "https://acct1.blob.core.windows.net:8443/d", false, false},
		{"the same registry", "https://" + reg + "/v2/team/other/blobs/x", false, false},
		{"a second hop", "https://acct1.blob.core.windows.net/again", false, false},
		{"a manifest", "https://acct1.blob.core.windows.net/d", true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			landed := 0
			answer := func(r *http.Request, code int, h, v string, body []byte) *http.Response {
				w := httptest.NewRecorder()
				if h != "" {
					w.Header().Set(h, v)
				}
				w.WriteHeader(code)
				_, _ = w.Write(body)
				res := w.Result()
				res.Request = r
				return res
			}
			c := NewRegistryClient(RegistryOptions{Auth: &flipSource{host: reg, repo: acrRepo}})
			c.hc.Transport = hostTransport(func(r *http.Request) *http.Response {
				authz := r.Header.Get("Authorization")
				switch {
				case strings.HasPrefix(r.URL.Path, "/v2/"+acrRepo+"/") && authz == "":
					return answer(r, http.StatusUnauthorized, "Www-Authenticate", `Bearer realm="https://`+reg+`/oauth2/token",service="`+reg+`"`, nil)
				case strings.HasPrefix(r.URL.Path, "/v2/"+acrRepo+"/"):
					return answer(r, http.StatusTemporaryRedirect, "Location", tc.to, nil)
				case r.URL.Path == "/again":
					return answer(r, http.StatusTemporaryRedirect, "Location", "https://acct2.blob.core.windows.net/d", nil)
				}
				landed++
				if authz != "" {
					t.Errorf("%s was sent an Authorization header", r.URL.Host)
				}
				if ref := r.Header.Get("Referer"); ref != "" {
					t.Errorf("%s was sent the Referer %s", r.URL.Host, ref)
				}
				return answer(r, http.StatusOK, "", "", blob)
			})
			var err error
			if ref := mustRef(t, reg+"/"+acrRepo+"@"+sum(imageBody)); tc.manifest {
				_, err = c.Manifest(context.Background(), ref)
			} else {
				_, err = c.Blob(context.Background(), ref, Descriptor{Digest: sum(blob), Size: int64(len(blob))})
			}
			if tc.want && (err != nil || landed != 1) || !tc.want && (!errors.Is(err, ErrRefusedTarget) || landed != 0) {
				t.Errorf("err = %v, %d reads at the redirect's host; want followed %v", err, landed, tc.want)
			}
		})
	}
}
