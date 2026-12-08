// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package store_test

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// An api_runs trust's exchange: the token's kind, the single-use record and the run's trust. Guarded by WARDYN_TEST_PG.

// apiRunsTrust creates an api_runs trust on a fresh identity ci-bot, with federation on.
func (f *inboundFix) apiRunsTrust(t *testing.T, name string, edit func(*types.InboundTrust)) types.InboundTrust {
	t.Helper()
	f.identity(t, "ci-bot", "")
	f.on(t)
	return f.trust(t, name, "ci-bot", func(in *types.InboundTrust) {
		in.Scope = types.InboundTrustScopeAPIRuns
		if edit != nil {
			edit(in)
		}
	})
}

func apiRunsToken(trust types.InboundTrust) types.APIToken {
	exp := time.Now().UTC().Add(10 * time.Minute)
	return types.APIToken{
		ID: uuid.New(), Principal: types.ServicePrincipalPrefix + trust.ServiceIdentity, Role: "user",
		UserType: types.UserTypeStandard, Groups: []string{}, Name: "exchange:" + trust.Name, ExpiresAt: &exp,
		Kind: types.APITokenKindAPIRuns,
	}
}

func replayKey(c byte) string { return strings.Repeat(string(c), 64) }

func (f *inboundFix) replayRows(t *testing.T) int {
	t.Helper()
	return rowCount(t, f.pool, `SELECT count(*) FROM inbound_exchange_replays`)
}

func TestCreateExchangedTokenAPIRunsSingleUse(t *testing.T) {
	f := newInboundFix(t)
	tr := f.apiRunsTrust(t, "ci-trust", nil)
	soon := time.Now().UTC().Add(5 * time.Minute)

	tok, err := f.st.CreateExchangedToken(f.ctx, tr, apiRunsToken(tr), "wdn_"+uuid.NewString(), &store.ExchangeReplay{SubjectSHA256: replayKey('a'), ExpiresAt: soon})
	if err != nil {
		t.Fatalf("first exchange = %v; want stored", err)
	}
	if tok.Kind != types.APITokenKindAPIRuns {
		t.Errorf("stored kind = %q; want api_runs", tok.Kind)
	}
	if n := f.replayRows(t); n != 1 {
		t.Fatalf("%d replay rows after the first exchange; want 1", n)
	}
	_, err = f.st.CreateExchangedToken(f.ctx, tr, apiRunsToken(tr), "wdn_"+uuid.NewString(), &store.ExchangeReplay{SubjectSHA256: replayKey('a'), ExpiresAt: soon})
	if !errors.Is(err, store.ErrInboundTokenReplayed) {
		t.Fatalf("second exchange of one key = %v; want ErrInboundTokenReplayed", err)
	}
	if n := rowCount(t, f.pool, `SELECT count(*) FROM inbound_trust_tokens WHERE trust_id = $1`, tr.ID); n != 1 {
		t.Errorf("%d linked tokens; want 1", n)
	}
}

func TestCreateExchangedTokenAPIRunsCapRefusalKeepsReplayUnspent(t *testing.T) {
	f := newInboundFix(t)
	tr := f.apiRunsTrust(t, "ci-trust", func(in *types.InboundTrust) { in.MaxLive = 1 })
	soon := time.Now().UTC().Add(5 * time.Minute)
	if _, err := f.st.CreateExchangedToken(f.ctx, tr, apiRunsToken(tr), "wdn_"+uuid.NewString(), &store.ExchangeReplay{SubjectSHA256: replayKey('a'), ExpiresAt: soon}); err != nil {
		t.Fatal(err)
	}
	_, err := f.st.CreateExchangedToken(f.ctx, tr, apiRunsToken(tr), "wdn_"+uuid.NewString(), &store.ExchangeReplay{SubjectSHA256: replayKey('b'), ExpiresAt: soon})
	if !errors.Is(err, store.ErrInboundTrustCap) {
		t.Fatalf("exchange over max_live = %v; want ErrInboundTrustCap", err)
	}
	if n := rowCount(t, f.pool, `SELECT count(*) FROM inbound_exchange_replays WHERE subject_sha256 = $1`, replayKey('b')); n != 0 {
		t.Errorf("a refused exchange left %d replay rows; want 0", n)
	}
}

func TestCreateExchangedTokenAPIRunsRefusesLongLife(t *testing.T) {
	f := newInboundFix(t)
	tr := f.apiRunsTrust(t, "ci-trust", func(in *types.InboundTrust) { in.TokenTTLSeconds = types.InboundTrustTTLMaxSeconds })
	soon := time.Now().UTC().Add(5 * time.Minute)
	long := apiRunsToken(tr)
	exp := time.Now().UTC().Add(20 * time.Minute)
	long.ExpiresAt = &exp
	_, err := f.st.CreateExchangedToken(f.ctx, tr, long, "wdn_"+uuid.NewString(), &store.ExchangeReplay{SubjectSHA256: replayKey('a'), ExpiresAt: soon})
	if !errors.Is(err, store.ErrInboundTokenTooLong) {
		t.Fatalf("a twenty-minute api_runs token = %v; want ErrInboundTokenTooLong", err)
	}
	if n := f.replayRows(t); n != 0 {
		t.Errorf("a refused exchange left %d replay rows; want 0", n)
	}
	exp = time.Now().UTC().Add(15 * time.Minute)
	if _, err = f.st.CreateExchangedToken(f.ctx, tr, long, "wdn_"+uuid.NewString(), &store.ExchangeReplay{SubjectSHA256: replayKey('a'), ExpiresAt: soon}); err != nil {
		t.Fatalf("a fifteen-minute api_runs token = %v; want stored", err)
	}
}

func TestCreateExchangedTokenAPIRunsPrunesOldReplays(t *testing.T) {
	f := newInboundFix(t)
	tr := f.apiRunsTrust(t, "ci-trust", nil)
	for _, row := range []struct {
		key string
		age string
	}{{replayKey('1'), "2 hours"}, {replayKey('2'), "1 minute"}} {
		if _, err := f.pool.Exec(f.ctx, `INSERT INTO inbound_exchange_replays (subject_sha256, expires_at) VALUES ($1, now() - $2::interval)`, row.key, row.age); err != nil {
			t.Fatal(err)
		}
	}
	soon := time.Now().UTC().Add(5 * time.Minute)
	if _, err := f.st.CreateExchangedToken(f.ctx, tr, apiRunsToken(tr), "wdn_"+uuid.NewString(), &store.ExchangeReplay{SubjectSHA256: replayKey('a'), ExpiresAt: soon}); err != nil {
		t.Fatal(err)
	}
	if n := rowCount(t, f.pool, `SELECT count(*) FROM inbound_exchange_replays WHERE subject_sha256 = $1`, replayKey('1')); n != 0 {
		t.Errorf("a row expired two hours ago was kept (%d)", n)
	}
	if n := rowCount(t, f.pool, `SELECT count(*) FROM inbound_exchange_replays WHERE subject_sha256 = $1`, replayKey('2')); n != 1 {
		t.Errorf("a row expired a minute ago was pruned (%d rows)", n)
	}
}

func TestCreateExchangedTokenKindMatchesScope(t *testing.T) {
	f := newInboundFix(t)
	api := f.apiRunsTrust(t, "api-trust", nil)
	plain := f.trust(t, "plain-trust", "ci-bot", nil)
	soon := time.Now().UTC().Add(5 * time.Minute)

	inboundOnAPI := apiRunsToken(api)
	inboundOnAPI.Kind = types.APITokenKindInbound
	if _, err := f.st.CreateExchangedToken(f.ctx, api, inboundOnAPI, "wdn_"+uuid.NewString(), nil); err == nil {
		t.Error("an inbound token was stored under an api_runs trust")
	}
	if _, err := f.st.CreateExchangedToken(f.ctx, plain, apiRunsToken(plain), "wdn_"+uuid.NewString(), &store.ExchangeReplay{SubjectSHA256: replayKey('c'), ExpiresAt: soon}); err == nil {
		t.Error("an api_runs token was stored under an inbound trust")
	}
	if _, err := f.st.CreateExchangedToken(f.ctx, plain, apiRunsToken(plain), "wdn_"+uuid.NewString(), nil); err == nil {
		t.Error("an api_runs token with no replay record was stored")
	}
	if _, err := exchange(t, f.st, plain); err != nil {
		t.Errorf("an inbound token under an inbound trust = %v; want stored", err)
	}
	if n := f.replayRows(t); n != 0 {
		t.Errorf("%d replay rows after refused exchanges; want 0", n)
	}
}

func TestExchangedTokenTrust(t *testing.T) {
	f := newInboundFix(t)
	tr := f.apiRunsTrust(t, "ci-trust", nil)
	soon := time.Now().UTC().Add(5 * time.Minute)
	tok, err := f.st.CreateExchangedToken(f.ctx, tr, apiRunsToken(tr), "wdn_"+uuid.NewString(), &store.ExchangeReplay{SubjectSHA256: replayKey('a'), ExpiresAt: soon})
	if err != nil {
		t.Fatal(err)
	}
	got, err := f.st.ExchangedTokenTrust(f.ctx, tok.ID)
	if err != nil || got != tr.ID {
		t.Fatalf("ExchangedTokenTrust = %v, %v; want %v", got, err, tr.ID)
	}
	if _, err := f.st.ExchangedTokenTrust(f.ctx, uuid.New()); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("an unlinked token = %v; want ErrNotFound", err)
	}
}

func TestInboundTrustScopeStored(t *testing.T) {
	f := newInboundFix(t)
	f.identity(t, "ci-bot", "")
	def := f.trust(t, "default-trust", "ci-bot", nil)
	if def.Scope != types.InboundTrustScopeInbound {
		t.Errorf("a trust created with no scope = %q; want inbound", def.Scope)
	}
	api := f.trust(t, "api-trust", "ci-bot", func(in *types.InboundTrust) { in.Scope = types.InboundTrustScopeAPIRuns })
	got, err := f.st.GetInboundTrust(f.ctx, api.ID)
	if err != nil || got.Scope != types.InboundTrustScopeAPIRuns {
		t.Fatalf("GetInboundTrust = %q, %v; want api_runs", got.Scope, err)
	}
	if _, _, err := f.st.CreateInboundTrust(f.ctx, func() types.InboundTrust {
		in := f.newTrust(t, "bad-trust", "ci-bot", "admin")
		in.Scope = "everything"
		return in
	}()); !errors.Is(err, store.ErrInboundTrustInvalid) {
		t.Errorf("an unknown scope = %v; want ErrInboundTrustInvalid", err)
	}
}

func TestRunCreatedViaTrust(t *testing.T) {
	f := newInboundFix(t)
	tr := f.apiRunsTrust(t, "ci-trust", nil)
	r := newRun(types.RunPending)
	r.CreatedViaTrust = &tr.ID
	created, err := f.st.CreateRun(f.ctx, r)
	if err != nil {
		t.Fatal(err)
	}
	got, err := f.st.GetRun(f.ctx, created.ID)
	if err != nil || got.CreatedViaTrust == nil || *got.CreatedViaTrust != tr.ID {
		t.Fatalf("GetRun CreatedViaTrust = %v, %v; want %v", got.CreatedViaTrust, err, tr.ID)
	}
	plain, err := f.st.CreateRun(f.ctx, newRun(types.RunPending))
	if err != nil {
		t.Fatal(err)
	}
	if got, err = f.st.GetRun(f.ctx, plain.ID); err != nil || got.CreatedViaTrust != nil {
		t.Errorf("a run with no trust reads CreatedViaTrust = %v, %v; want nil", got.CreatedViaTrust, err)
	}
}
