// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package imageadmit

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"
)

// maxACRRepos bounds the identities ACRRegistries keeps: one per repository read, and members name the repositories.
const maxACRRepos = 1024

// ACRRegistries is image admission's CredentialSource when WARDYN_REGISTRY_ACR_IDENTITY_HOSTS lists Azure Container
// Registries. Every host gets the auth file's credential. A repository on a listed host that the file has no entry
// for is read with the pod's workload identity: one ACRIdentity per repository, all sharing one cached Entra token.
type ACRRegistries struct {
	file   CredentialSource
	hosts  map[string]bool
	tenant string
	entra  func(context.Context) (string, time.Duration, error)

	mu    sync.Mutex
	repos map[string]*ACRIdentity
}

// NewACRRegistries serves every repository on hosts with the identity entra exchanges, in tenant, while file has no
// credential for the host. A host must be <name>.azurecr.io (no port, no custom domain), listed once; hosts is not
// empty. entra's token is kept until near its expiry and shared by every repository.
func NewACRRegistries(file CredentialSource, hosts []string, tenant string, entra func(context.Context) (string, time.Duration, error)) (*ACRRegistries, error) {
	if len(hosts) == 0 {
		return nil, fmt.Errorf("no Azure Container Registry host is listed")
	}
	set := make(map[string]bool, len(hosts))
	for _, h := range hosts {
		host, ok := acrHost(strings.ToLower(h))
		if !ok || host != strings.ToLower(h) {
			return nil, fmt.Errorf("%q is not an Azure Container Registry host (<name>.azurecr.io, no port)", h)
		}
		if set[host] {
			return nil, fmt.Errorf("%q is listed twice", h)
		}
		set[host] = true
	}
	return newACRRegistries(file, set, tenant, entra), nil
}

func newACRRegistries(file CredentialSource, hosts map[string]bool, tenant string, entra func(context.Context) (string, time.Duration, error)) *ACRRegistries {
	var mu sync.Mutex
	var cached expiring
	shared := func(ctx context.Context) (string, time.Duration, error) {
		mu.Lock()
		defer mu.Unlock()
		now := time.Now()
		if cached.fresh(now) {
			return cached.value, cached.expires.Sub(now), nil
		}
		tok, ttl, err := entra(ctx)
		if err != nil {
			return "", 0, err
		}
		cached = newExpiring(tok, now, now.Add(ttl))
		return tok, ttl, nil
	}
	return &ACRRegistries{file: file, hosts: hosts, tenant: tenant, entra: shared, repos: map[string]*ACRIdentity{}}
}

// Lookup is the auth file's credential for host; the identity is never one.
func (s *ACRRegistries) Lookup(host string) (RegistryAuth, bool, error) {
	if s.file == nil {
		return RegistryAuth{}, false, nil
	}
	return s.file.Lookup(host)
}

// serves reports whether the identity reads repo on host: any repository of a listed host.
func (s *ACRRegistries) serves(host string, repo string) bool { return s.hosts[host] && repo != "" }

// repositoryToken is repo's pull token on registry, minted by the identity kept for that host and repository.
func (s *ACRRegistries) repositoryToken(ctx context.Context, hc *http.Client, registry, repo string) (string, time.Time, error) {
	host := normalizeHost(registry)
	key := host + "|" + repo
	s.mu.Lock()
	id := s.repos[key]
	if id == nil {
		if len(s.repos) >= maxACRRepos {
			clear(s.repos)
		}
		id = &ACRIdentity{file: s.file, host: host, repo: repo, tenant: s.tenant, entra: s.entra, now: time.Now}
		s.repos[key] = id
	}
	s.mu.Unlock()
	return id.repositoryToken(ctx, hc, registry, repo)
}

// invalidate forgets the access token tok on every identity; each matches only its own.
func (s *ACRRegistries) invalidate(tok string, refresh bool) {
	s.mu.Lock()
	ids := make([]*ACRIdentity, 0, len(s.repos))
	for _, id := range s.repos {
		ids = append(ids, id)
	}
	s.mu.Unlock()
	for _, id := range ids {
		id.invalidate(tok, refresh)
	}
}
