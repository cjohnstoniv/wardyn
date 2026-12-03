// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package broker

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/google/uuid"
)

// FakeGitHubMinter is a deterministic GitHubMinter for tests. It records the
// last request so tests can assert the broker passed exactly the clamped
// scope, and returns a synthetic token.
type FakeGitHubMinter struct {
	mu sync.Mutex

	// Token/Expiry returned by MintInstallationToken (Expiry defaults to +1h).
	Token  string
	Expiry time.Time
	// Err, if set, is returned (to exercise the failure-audit path).
	Err error

	// Captured inputs from the last call.
	LastRepos       []string
	LastPermissions map[string]string
	LastTTL         time.Duration
	Calls           int

	// RefRulesetConfined/Detail/Err drive VerifyRefRuleset. Zero value is "not
	// confined"; a test wanting the WARDYN_GITHUB_REQUIRE_REF_RULESET gate to
	// PASS must set it explicitly.
	RefRulesetConfined bool
	RefRulesetDetail   string
	RefRulesetErr      error
	// LastVerifiedRepos records every repo VerifyRefRuleset was asked about.
	LastVerifiedRepos []string

	// Revoked/RevokedTokens let a test assert every discarded token was
	// revoked (Revoked == Calls-1 on a lost race) and the returned one was not.
	Revoked       int
	RevokedTokens []string
	// RevokeErr, if set, is returned by Revoke; a failed revoke must not
	// change the caller's own error (best-effort contract).
	RevokeErr error

	// Branches/DefaultBranch/BranchesTruncated/BranchesErr drive ListBranches;
	// LastListedRepos records every repo it was asked about.
	Branches          []string
	DefaultBranch     string
	BranchesTruncated bool
	BranchesErr       error
	LastListedRepos   []string

	// RootFiles/RootFilesErr drive ReadRootFiles; LastReadRepos records every repo it was asked about, so a
	// test can assert that nothing was read.
	RootFiles     []File
	RootFilesErr  error
	LastReadRepos []string

	// AppPermissions is the App's own grant InstallationPermissions answers
	// with; AppPermissionsErr, if set, is returned instead.
	AppPermissions    map[string]string
	AppPermissionsErr error
}

func (f *FakeGitHubMinter) InstallationPermissions(_ context.Context, _ string) (map[string]string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.AppPermissions, f.AppPermissionsErr
}

func (f *FakeGitHubMinter) ListBranches(_ context.Context, repo string, _ int) ([]string, string, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.LastListedRepos = append(f.LastListedRepos, repo)
	if f.BranchesErr != nil {
		return nil, "", false, f.BranchesErr
	}
	return f.Branches, f.DefaultBranch, f.BranchesTruncated, nil
}

// ReadRootFiles answers the files RootFiles holds whose names are asked for, in the order they are asked, with the
// real read's byte cap: a larger one comes back named and without text.
func (f *FakeGitHubMinter) ReadRootFiles(_ context.Context, repo string, names []string, maxBytes int) ([]File, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.LastReadRepos = append(f.LastReadRepos, repo)
	if f.RootFilesErr != nil {
		return nil, f.RootFilesErr
	}
	var out []File
	for _, name := range names {
		for _, file := range f.RootFiles {
			if file.Name != name {
				continue
			}
			if file.Size = max(file.Size, len(file.Text)); file.Size > maxBytes {
				file.Text, file.TooLarge = "", true
			}
			out = append(out, file)
		}
	}
	return out, nil
}

// ReadFile answers the RootFiles entry named path with the real read's byte cap, at ref or the fake's
// DefaultBranch, and ErrGitHubRefused for a path it does not hold.
func (f *FakeGitHubMinter) ReadFile(_ context.Context, repo, ref, path string, maxBytes int) (File, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.LastReadRepos = append(f.LastReadRepos, repo)
	if f.RootFilesErr != nil {
		return File{}, f.RootFilesErr
	}
	for _, file := range f.RootFiles {
		if file.Name != path {
			continue
		}
		file.Branch = cmp.Or(ref, f.DefaultBranch)
		if file.Size = max(file.Size, len(file.Text)); file.Size > maxBytes {
			file.Text, file.TooLarge = "", true
		}
		return file, nil
	}
	return File{}, fmt.Errorf("%w: %s is not a file", ErrGitHubRefused, path)
}

func (f *FakeGitHubMinter) MintInstallationToken(_ context.Context, repos []string, permissions map[string]string, ttl time.Duration) (string, time.Time, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.Calls++
	f.LastRepos = repos
	f.LastPermissions = permissions
	f.LastTTL = ttl
	// Reproduce the real minter's one precondition: an installation token is
	// per-installation, owner derived from the first repo, so an empty repo
	// list cannot mint.
	if len(repos) == 0 {
		return "", time.Time{}, errors.New("broker: github token requires at least one repo")
	}
	if f.Err != nil {
		return "", time.Time{}, f.Err
	}
	tok := f.Token
	if tok == "" {
		tok = "ghs_faketoken_" + uuid.NewString()
	}
	exp := f.Expiry
	if exp.IsZero() {
		exp = time.Now().Add(time.Hour)
	}
	return tok, exp, nil
}

// Revoke records the hand-back. An empty token is a no-op, as in the real
// minter, so it does not inflate the revoke count a test asserts on.
func (f *FakeGitHubMinter) Revoke(_ context.Context, token string) error {
	if token == "" {
		return nil
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.Revoked++
	f.RevokedTokens = append(f.RevokedTokens, token)
	return f.RevokeErr
}

func (f *FakeGitHubMinter) VerifyRefRuleset(_ context.Context, repo string) (bool, string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.LastVerifiedRepos = append(f.LastVerifiedRepos, repo)
	if f.RefRulesetErr != nil {
		return false, "", f.RefRulesetErr
	}
	detail := f.RefRulesetDetail
	if detail == "" {
		detail = repo + ": fake minter, no ruleset behind it."
	}
	return f.RefRulesetConfined, detail, nil
}
