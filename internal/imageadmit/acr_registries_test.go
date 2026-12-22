// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package imageadmit

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/cjohnstoniv/wardyn/internal/entra"
)

const otherRepo = "team/other"

// registries serves every repository on the fake's host with an Entra exchange of the projected token. The fake
// is at example.com:<port>, which NewACRRegistries refuses, so the set is built directly.
func (f *acrFake) registries(file CredentialSource, hosts ...string) *ACRRegistries {
	authority, _ := url.Parse(f.entra.URL)
	set := map[string]bool{}
	for _, h := range hosts {
		set[h] = true
	}
	return newACRRegistries(file, set, "tenant-1", func(ctx context.Context) (string, time.Duration, error) {
		return entra.Exchange(ctx, f.entra.Client(), authority, "tenant-1", "client-1", ACRScope, federatedToken)
	})
}

func TestACRRegistriesReadsAnyRepoOnListedHost(t *testing.T) {
	f := newACRFake(t)
	otherToken := fakeJWT("other", time.Now().Add(time.Hour))
	f.serveRepo(otherRepo, otherToken)
	auth := f.registries(mapAuth{}, host(f.acr))
	for repo, want := range map[string]string{acrRepo: f.access, otherRepo: otherToken} {
		if err := f.manifest(t, auth, repo); err != nil {
			t.Fatalf("%s: %v", repo, err)
		}
		if got, _ := f.lastBearer.Load().(string); repo == acrRepo && got != want {
			t.Errorf("%s read with %q, want its own token", repo, got)
		}
	}
	// Each repository asked /oauth2/token for its own scope (the fake refuses any other), from one Entra token.
	if f.entraCalls.Load() != 1 || f.exchanges.Load() != 2 || f.tokenCalls.Load() != 2 {
		t.Errorf("entra %d, exchange %d, token %d calls; want 1, 2 and 2", f.entraCalls.Load(), f.exchanges.Load(), f.tokenCalls.Load())
	}
}

func TestACRRegistriesUnlistedHostIsAnonymous(t *testing.T) {
	f := newACRFake(t)
	err := f.manifest(t, f.registries(mapAuth{}, "other.azurecr.io"), acrRepo)
	var un *Unavailable
	if !errors.As(err, &un) || un.Cause != CauseUnauthorized || un.HasCredential || un.Identity {
		t.Fatalf("an unlisted host: %v, want a 401 with no credential", err)
	}
	if f.entraCalls.Load()+f.exchanges.Load() != 0 {
		t.Errorf("the identity was used for an unlisted host (entra %d, exchange %d)", f.entraCalls.Load(), f.exchanges.Load())
	}
}

func TestACRRegistriesAuthFileEntryWins(t *testing.T) {
	f := newACRFake(t)
	f.staticAccess = fakeJWT("static", time.Now().Add(time.Hour))
	auth := f.registries(mapAuth{host(f.acr): {IdentityToken: staticIdentityToken}}, host(f.acr))
	if err := f.manifest(t, auth, acrRepo); err != nil {
		t.Fatal(err)
	}
	if got, _ := f.lastBearer.Load().(string); got != f.staticAccess {
		t.Errorf("read with %q, want the auth file's token", got)
	}
	if f.entraCalls.Load()+f.exchanges.Load() != 0 {
		t.Error("the identity was asked while the auth file had an entry for the host")
	}
}

// A rejected token drops only its own repository's access token; a second rejection drops that repository's
// refresh token too, so the next read exchanges again.
func TestACRRegistriesInvalidateIsPerRepository(t *testing.T) {
	f := newACRFake(t)
	exp := time.Now().Add(time.Hour)
	f.serveRepo(otherRepo, fakeJWT("other", exp))
	s := f.registries(mapAuth{}, host(f.acr))
	c := newTestClient(t, s, testGuard(), nil, f.acr)
	hc := *c.hc
	hc.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	token := func(repo string) string {
		t.Helper()
		tok, _, err := s.repositoryToken(context.Background(), &hc, host(f.acr), repo)
		if err != nil {
			t.Fatalf("%s: %v", repo, err)
		}
		return tok
	}
	calls := func() [2]int32 { return [2]int32{f.exchanges.Load(), f.tokenCalls.Load()} }
	a1, b1 := token(acrRepo), token(otherRepo)
	if got := calls(); got != [2]int32{2, 2} {
		t.Fatalf("exchange/token calls %v, want [2 2]", got)
	}
	f.access = fakeJWT("access-2", exp)
	s.invalidate(a1, false)
	if a2 := token(acrRepo); a2 != f.access || a2 == a1 {
		t.Errorf("A's token after the rejection = %q, want a new one", a2)
	}
	if got := calls(); got != [2]int32{2, 3} {
		t.Errorf("after A's first rejection exchange/token calls %v, want [2 3] (a new access token, no new exchange)", got)
	}
	if token(otherRepo) != b1 || calls() != [2]int32{2, 3} {
		t.Error("B was minted again for A's rejection")
	}
	s.invalidate(f.access, true)
	token(acrRepo)
	if got := calls(); got != [2]int32{3, 4} {
		t.Errorf("after A's second rejection exchange/token calls %v, want [3 4] (the refresh token dropped)", got)
	}
	if token(otherRepo) != b1 || calls() != [2]int32{3, 4} {
		t.Error("B lost its tokens to A's rejections")
	}
}

func TestNewACRRegistriesRefusesHosts(t *testing.T) {
	entraOK := func(context.Context) (string, time.Duration, error) { return "t", time.Hour, nil }
	for name, tc := range map[string]struct {
		hosts []string
		want  string
	}{
		"a custom domain":  {[]string{"registry.example.com"}, `"registry.example.com" is not an Azure Container Registry host`},
		"a port":           {[]string{"x.azurecr.io:443"}, `"x.azurecr.io:443" is not an Azure Container Registry host`},
		"no name":          {[]string{".azurecr.io"}, `".azurecr.io" is not an Azure Container Registry host`},
		"a subdomain":      {[]string{"a.b.azurecr.io"}, `"a.b.azurecr.io" is not an Azure Container Registry host`},
		"an inner space":   {[]string{"a b.azurecr.io"}, `"a b.azurecr.io" is not an Azure Container Registry host`},
		"two hyphens":      {[]string{"a-b-c.azurecr.io"}, `"a-b-c.azurecr.io" is not an Azure Container Registry host`},
		"an empty hash":    {[]string{"a-.azurecr.io"}, `"a-.azurecr.io" is not an Azure Container Registry host`},
		"an empty name":    {[]string{"-abc.azurecr.io"}, `"-abc.azurecr.io" is not an Azure Container Registry host`},
		"an empty list":    {nil, "no Azure Container Registry host is listed"},
		"a listed twice":   {[]string{"x.azurecr.io", "X.azurecr.io"}, "is listed twice"},
		"one good one bad": {[]string{"x.azurecr.io", "y.example.com"}, `"y.example.com" is not an Azure Container Registry host`},
	} {
		if _, err := NewACRRegistries(mapAuth{}, tc.hosts, "t", entraOK); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: err = %v, want one containing %q", name, err, tc.want)
		}
	}
	// A domain name label scope registry's login server is <name>-<hash>.azurecr.io.
	if dnl, err := NewACRRegistries(mapAuth{}, []string{"contosoacr-e7ggejfuhzhgedc8.azurecr.io"}, "t", entraOK); err != nil || !dnl.serves("contosoacr-e7ggejfuhzhgedc8.azurecr.io", "team/app") {
		t.Errorf("a domain name label host: %v, want it served", err)
	}
	s, err := NewACRRegistries(mapAuth{}, []string{"x.azurecr.io", "y.azurecr.io"}, "t", entraOK)
	if err != nil || !s.serves("x.azurecr.io", "team/app") || !s.serves("y.azurecr.io", "a") || s.serves("z.azurecr.io", "a") || s.serves("x.azurecr.io", "") {
		t.Errorf("listed hosts: %v, serves answers wrongly", err)
	}
}

// The Entra token is exchanged once for every repository, and once more after it nears its expiry.
func TestACRRegistriesShareOneEntraToken(t *testing.T) {
	var calls int
	ttl := time.Hour
	s := newACRRegistries(nil, map[string]bool{"x.azurecr.io": true}, "t", func(context.Context) (string, time.Duration, error) {
		calls++
		return "entra", ttl, nil
	})
	for _, repo := range []string{"a", "b", "c"} {
		tok, d, err := s.entra(context.Background())
		if err != nil || tok != "entra" || d <= 0 || d > time.Hour {
			t.Fatalf("%s: %q, %v, %v", repo, tok, d, err)
		}
	}
	if calls != 1 {
		t.Errorf("%d Entra calls for three reads, want 1", calls)
	}
}

// A read the identity served and the registry refused says so, for the refusal sentence.
func TestACRRegistriesRefusalIsAnIdentityRefusal(t *testing.T) {
	f := newACRFake(t)
	f.tokenStatus = http.StatusUnauthorized
	err := f.manifest(t, f.registries(mapAuth{}, host(f.acr)), acrRepo)
	var un *Unavailable
	if !errors.As(err, &un) || un.Cause != CauseUnauthorized || !un.Identity || !un.HasCredential {
		t.Fatalf("a refused identity: %v, want a 401 marked as the identity's", err)
	}
	f.noSecret(t, "refused identity", err)
}

// An Entra failure through the real read path: the member's sentence is fixed and carries nothing of the error,
// which the operator's log (LogDetail) has once, unwrapped.
func TestACRRegistriesEntraFailureStaysOutOfTheMemberSentence(t *testing.T) {
	f := newACRFake(t)
	s := newACRRegistries(mapAuth{}, map[string]bool{host(f.acr): true}, "tenant-1", func(context.Context) (string, time.Duration, error) {
		return "", 0, errors.New("open /var/run/secrets/azure/tokens/token: no such file (tenant tenant-secret-1)")
	})
	err := f.manifest(t, s, acrRepo)
	var un *Unavailable
	if !errors.As(err, &un) || un.Cause != CauseIdentity || !un.Identity {
		t.Fatalf("an Entra failure: %v, want CauseIdentity", err)
	}
	detail := unavailableDetail(mustRef(t, host(f.acr)+"/"+acrRepo+"@"+sum(imageBody)), err)
	if strings.Contains(detail, "/var/run") || strings.Contains(detail, "tenant-secret-1") {
		t.Errorf("the member's detail carries the error: %q", detail)
	}
	if got := LogDetail(err); got != "open /var/run/secrets/azure/tokens/token: no such file (tenant tenant-secret-1)" {
		t.Errorf("LogDetail = %q, want the error as the identity returned it (no second wrapper)", got)
	}
}
