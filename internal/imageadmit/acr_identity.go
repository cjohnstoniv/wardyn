// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package imageadmit

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

// acrSuffix is the only registry domain ACRIdentity serves: Azure Container Registry's public one.
const acrSuffix = ".azurecr.io"

// ACRScope is the Entra scope of an Azure Container Registry token.
const ACRScope = "https://containerregistry.azure.net/.default"

// ACRIdentity is the CredentialSource of wardynd's proxy image proof. Every host gets the auth file's credential.
// The proxy image's own Azure Container Registry repository, when the file has no entry for its host, gets a pull
// token minted with the pod's Entra workload identity: the Entra token is exchanged at that registry's
// /oauth2/exchange, then /oauth2/token is asked for pull on that repository, a scope derived here and never taken
// from a challenge. No other repository or host is read with it. (A run's image is read with the identity only
// through ACRRegistries, for the hosts the operator lists.)
type ACRIdentity struct {
	file   CredentialSource
	host   string
	repo   string
	tenant string
	entra  func(context.Context) (string, time.Duration, error)
	now    func() time.Time

	// mu is held through a refresh, so one exchange runs at a time and the callers waiting get its tokens.
	mu      sync.Mutex
	aad     expiring
	refresh expiring
	access  expiring
}

// expiring is a token and when to replace it, before it expires.
type expiring struct {
	value     string
	expires   time.Time
	refreshAt time.Time
}

// newExpiring replaces value 5 minutes before expires, or halfway there for a shorter life; one already expired
// is never fresh.
func newExpiring(value string, now, expires time.Time) expiring {
	margin := max(0, min(5*time.Minute, expires.Sub(now)/2))
	return expiring{value: value, expires: expires, refreshAt: expires.Add(-margin)}
}

// opaqueTokenLife is how long a registry token with no readable exp claim is used.
const opaqueTokenLife = time.Minute

// tokenExpiry is tok's exp claim, past or not, else now plus opaqueTokenLife.
func tokenExpiry(tok string, now time.Time) time.Time {
	if exp, ok := jwtExpiry(tok); ok {
		return exp
	}
	return now.Add(opaqueTokenLife)
}

func (e expiring) fresh(now time.Time) bool { return e.value != "" && now.Before(e.refreshAt) }

// NewACRIdentity serves image's repository with the identity entra exchanges, in tenant. It is false when image
// does not name a repository on a <name>.azurecr.io registry (no port, no custom domain). A read uses it only
// while file has no credential for that registry (RegistryClient decides on each read).
func NewACRIdentity(file CredentialSource, image, tenant string, entra func(context.Context) (string, time.Duration, error)) (*ACRIdentity, bool) {
	ref, err := ParseRef(image)
	if err != nil {
		return nil, false
	}
	host, ok := acrHost(ref.Registry)
	if !ok {
		return nil, false
	}
	return &ACRIdentity{file: file, host: host, repo: ref.Repo, tenant: tenant, entra: entra, now: time.Now}, true
}

// acrHost is registry as a <name>.azurecr.io host (no port, no custom domain), normalized; false for any other.
// A registry name is letters and digits only; a registry with a domain name label scope adds one "-<hash>" of
// letters and digits (<name>-<hash>.azurecr.io), so the label is one or two such parts joined by a hyphen.
func acrHost(registry string) (string, bool) {
	host := normalizeHost(registry)
	label, ok := strings.CutSuffix(host, acrSuffix)
	if !ok {
		return "", false
	}
	name, hash, dnl := strings.Cut(label, "-")
	if !alnum(name) || (dnl && !alnum(hash)) {
		return "", false
	}
	return host, true
}

// alnum reports whether s is non-empty lower-case letters and digits.
func alnum(s string) bool {
	return s != "" && strings.IndexFunc(s, func(r rune) bool { return (r < 'a' || r > 'z') && (r < '0' || r > '9') }) < 0
}

// Lookup is the auth file's credential for host; the identity is never one.
func (s *ACRIdentity) Lookup(host string) (RegistryAuth, bool, error) {
	if s.file == nil {
		return RegistryAuth{}, false, nil
	}
	return s.file.Lookup(host)
}

// serves reports whether the identity reads repo on host.
func (s *ACRIdentity) serves(host, repo string) bool { return host == s.host && repo == s.repo }

// invalidate forgets the access token tok, one the registry rejected, so the next repositoryToken mints another;
// with refresh, the refresh token too, so the next one exchanges again and picks up a role granted since.
func (s *ACRIdentity) invalidate(tok string, refresh bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.access.value == tok {
		s.access = expiring{}
		if refresh {
			s.refresh = expiring{}
		}
	}
}

// repositoryToken is a pull token for the served repository and when to stop using it, reusing each token until
// it is near expiry. hc follows no redirect. An error is an *Unavailable and never carries a token. repo is the
// repository the read names; choose() has already checked serves, so it is s.repo.
func (s *ACRIdentity) repositoryToken(ctx context.Context, hc *http.Client, registry, _ string) (string, time.Time, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	if s.access.fresh(now) {
		return s.access.value, s.access.refreshAt, nil
	}
	if !s.refresh.fresh(now) {
		if !s.aad.fresh(now) {
			tok, ttl, err := s.entra(ctx)
			if err != nil {
				return "", time.Time{}, &Unavailable{Cause: CauseIdentity, Host: s.host, Registry: registry, Identity: true,
					Err: err}
			}
			s.aad = newExpiring(tok, now, now.Add(ttl))
		}
		form := url.Values{"grant_type": {"access_token"}, "service": {s.host}, "access_token": {s.aad.value}}
		if s.tenant != "" {
			form.Set("tenant", s.tenant)
		}
		rt, err := s.post(ctx, hc, registry, "/oauth2/exchange", form, "refresh_token")
		if err != nil {
			s.aad = expiring{}
			return "", time.Time{}, err
		}
		s.refresh = newExpiring(rt, now, tokenExpiry(rt, now))
	}
	at, err := s.post(ctx, hc, registry, "/oauth2/token", url.Values{"grant_type": {"refresh_token"}, "service": {s.host},
		"scope": {"repository:" + s.repo + ":pull"}, "refresh_token": {s.refresh.value}}, "access_token")
	if err != nil {
		s.refresh = expiring{}
		return "", time.Time{}, err
	}
	s.access = newExpiring(at, now, tokenExpiry(at, now))
	return at, s.access.refreshAt, nil
}

// post sends form to path on the registry and returns the answer's field.
func (s *ACRIdentity) post(ctx context.Context, hc *http.Client, registry, path string, form url.Values, field string) (string, error) {
	u := url.URL{Scheme: "https", Host: s.host, Path: path}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u.String(), strings.NewReader(form.Encode()))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := hc.Do(req)
	if err != nil {
		return "", classify(err, s.host, registry)
	}
	defer resp.Body.Close()
	switch {
	case resp.StatusCode == http.StatusOK:
	case resp.StatusCode/100 == 3:
		return "", &Unavailable{Cause: CauseRefused, Host: s.host, Registry: registry, Err: fmt.Errorf("%w: the registry's token service redirected", ErrRefusedTarget)}
	case resp.StatusCode == http.StatusUnauthorized:
		return "", &Unavailable{Cause: CauseUnauthorized, Host: s.host, Registry: registry, HasCredential: true, Identity: true}
	case resp.StatusCode == http.StatusForbidden:
		return "", &Unavailable{Cause: CauseForbidden, Host: s.host, Registry: registry, HasCredential: true, Identity: true}
	default:
		return "", &Unavailable{Cause: CauseServer, Host: s.host, Registry: registry, Err: fmt.Errorf("token request: status %d", resp.StatusCode)}
	}
	var body map[string]any
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxTokenBytes)).Decode(&body); err != nil {
		return "", &Unavailable{Cause: CauseServer, Host: s.host, Registry: registry, Err: fmt.Errorf("token response is not JSON")}
	}
	v, _ := body[field].(string)
	if v == "" {
		return "", &Unavailable{Cause: CauseServer, Host: s.host, Registry: registry, Err: fmt.Errorf("token response has no token")}
	}
	return v, nil
}

// jwtExpiry is a registry token's exp claim, read without checking the signature (the registry checks it; this
// only decides when to ask again). It is false for a token with none.
func jwtExpiry(tok string) (time.Time, bool) {
	parts := strings.Split(tok, ".")
	if len(parts) != 3 {
		return time.Time{}, false
	}
	b, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return time.Time{}, false
	}
	var claims struct {
		Exp int64 `json:"exp"`
	}
	if json.Unmarshal(b, &claims) != nil || claims.Exp == 0 {
		return time.Time{}, false
	}
	return time.Unix(claims.Exp, 0), true
}
