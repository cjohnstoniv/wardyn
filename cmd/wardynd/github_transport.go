// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"sync"

	"github.com/cjohnstoniv/wardyn/internal/api"
	"github.com/cjohnstoniv/wardyn/internal/broker"
	"github.com/cjohnstoniv/wardyn/internal/egresslist"
	"github.com/cjohnstoniv/wardyn/internal/secretstore"
	"github.com/cjohnstoniv/wardyn/internal/store"
)

// githubGuardStore is the two store reads the GitHub minter's guard needs.
type githubGuardStore interface {
	siteConfigReader
	store.BoundaryStore
}

// guardedGitHubTransport carries the egress list reader's GitHub requests through the list fetch's guard: https
// only, no host the boundary denies, and no address the guard refuses. The boundary's denied domains and the site's
// internal hosts are read at each request, so a change to either applies without a restart. The guarded transport
// is kept while they stay the same and is replaced, its idle connections closed, when they change. Its connections
// are reused only on a direct dial: with a proxy chosen, the guard resolves the host itself, asks the proxy to
// CONNECT to the checked address and opens a connection per request.
type guardedGitHubTransport struct {
	st githubGuardStore

	mu  sync.Mutex
	key string
	rt  http.RoundTripper
}

func newGuardedGitHubTransport(st githubGuardStore) *guardedGitHubTransport {
	return &guardedGitHubTransport{st: st}
}

func (t *guardedGitHubTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	rt, err := t.current(req.Context())
	if err != nil {
		return nil, err
	}
	return rt.RoundTrip(req)
}

// current is the guarded transport for the guard's configuration as it stands now. A store error is an error: no
// request goes out on a guard that could not be configured.
func (t *guardedGitHubTransport) current(ctx context.Context) (http.RoundTripper, error) {
	base, ok := http.DefaultTransport.(*http.Transport)
	if !ok {
		return nil, errors.New("wardynd: the default HTTP transport is not an *http.Transport; the GitHub guard cannot be built on it")
	}
	sc, err := t.st.GetSiteConfig(ctx)
	if err != nil {
		return nil, err
	}
	b, err := t.st.GetBoundary(ctx)
	if err != nil {
		return nil, err
	}
	opts := egresslist.FetchOptions{Base: base, InternalHosts: sc.InternalHosts}
	if b.Spec.DeniedDomains != nil {
		opts.DeniedDomains = *b.Spec.DeniedDomains
	}
	key, err := json.Marshal([2]any{opts.InternalHosts, opts.DeniedDomains})
	if err != nil {
		return nil, err
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.rt != nil && t.key == string(key) {
		return t.rt, nil
	}
	if c, ok := t.rt.(interface{ CloseIdleConnections() }); ok {
		c.CloseIdleConnections()
	}
	t.rt, t.key = egresslist.GuardedTransport(base, opts), string(key)
	return t.rt, nil
}

// buildGitHubMinter arms the LAZY GitHub minter: it reads the App credentials
// (github-app-id / github-app-key) on the FIRST mint, not here, so adding those
// secrets after boot no longer needs a wardynd restart before github_token
// grants can mint. A github_token grant that reaches mint with the secrets still
// absent fails closed with a clear error. Construction only validates the secret
// NAMES; an error there is logged, not fatal.
// secrets is the raw (operator-namespace) store, never a caller's .For(owner)
// view — the GitHub App credential is operator-provisioned, not per-member.
func buildGitHubMinter(secrets secretstore.Store) broker.GitHubMinter {
	gh, err := broker.NewGitHubMinter(secrets, githubMinterConfig(nil))
	if err != nil {
		slog.Warn("wardynd: github minter unavailable (github_token grants will fail closed)", slog.Any("err", err))
		return nil
	}
	slog.Info("wardynd: lazy github minter armed; App credentials are read on first mint (no restart needed after adding them)",
		slog.String("app_id_secret", secretGitHubAppID),
		slog.String("app_key_secret", secretGitHubAppKey),
	)
	return gh
}

func githubMinterConfig(rt http.RoundTripper) broker.GitHubMinterConfig {
	return broker.GitHubMinterConfig{
		AppIDSecret:      secretGitHubAppID,
		PrivateKeySecret: secretGitHubAppKey,
		Transport:        rt,
	}
}

// buildGitHubMinters is the shared minter and the egress list reader's. The reader is a minter of its own whose
// requests all go through the list fetch's guard (guardedGitHubTransport); the shared one keeps the default
// transport, so token mints, branch lists and ruleset checks travel through the daemon proxy as they always have.
// The reader is nil when the minter is.
func buildGitHubMinters(secrets secretstore.Store, st githubGuardStore) (broker.GitHubMinter, api.ListFileReader) {
	shared := buildGitHubMinter(secrets)
	if shared == nil {
		return nil, nil
	}
	lm, err := broker.NewGitHubMinter(secrets, githubMinterConfig(newGuardedGitHubTransport(st)))
	if err != nil {
		return shared, nil
	}
	rd, _ := lm.(api.ListFileReader)
	return shared, rd
}
