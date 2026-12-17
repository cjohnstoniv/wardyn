// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/adoscope"
	"github.com/cjohnstoniv/wardyn/internal/broker"
	"github.com/cjohnstoniv/wardyn/internal/egress"
	"github.com/cjohnstoniv/wardyn/internal/identity"
	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
	"github.com/cjohnstoniv/wardyn/test/entrafake"
)

// grantListFailsStore answers every other call as the wrapped store does and
// fails the run's grant list the way a transient store outage does.
type grantListFailsStore struct{ store.Store }

func (grantListFailsStore) ListGrantsByRun(context.Context, uuid.UUID) ([]types.CredentialGrant, error) {
	return nil, errors.New("store: connection reset by peer")
}

// A grant list that did not answer is a transient 503, never a missing
// snapshot: the proxy keeps its last-good header across a 503 and drops it on
// a 403. The arms are called directly: the HTTP door reads the grant list
// first and answers the same 503 itself, so it never reaches the arm.
func TestResolveAWSSSOInjection_GrantListErrorIsStoreUnavailable(t *testing.T) {
	f := newReauthFixture(t, nil)
	f.putBlob(t, "alice@example.com", liveSSOBlob())
	f.srv.cfg.Store = grantListFailsStore{f.srv.cfg.Store}

	w := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodGet, "/api/v1/internal/injection/"+f.grantID.String(), nil)
	handled := f.srv.resolveAWSSSOInjection(w, r,
		&identity.Claims{RunID: f.runID, Sub: "alice@example.com", SPIFFEID: "spiffe://wardyn.local/run"},
		f.brk.minted, f.grantID)
	if !handled || w.Code != http.StatusServiceUnavailable || !strings.Contains(w.Body.String(), `"reason":"`+reasonSinkStoreUnavailable+`"`) {
		t.Fatalf("resolve = handled %v %d %s, want 503 %s", handled, w.Code, w.Body.String(), reasonSinkStoreUnavailable)
	}
	if strings.Contains(w.Body.String(), reauthToken) {
		t.Errorf("a refused resolve carries the token: %s", w.Body.String())
	}
	if f.audit.secretReadFailures(reasonSinkStoreUnavailable) != 1 {
		t.Error("want exactly one secret.read failure row naming store_unavailable")
	}
}

// The provider key arm answers 503 for a grant list that could not be read.
func TestProviderKeySink_GrantListErrorIsStoreUnavailable(t *testing.T) {
	h, st, g := keySinkGrant(t)
	h.srv.cfg.Store = grantListFailsStore{h.srv.cfg.Store}
	w := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodGet, "/api/v1/internal/injection/"+g.ID.String(), nil)
	handled := h.srv.resolveProviderKeyInjection(w, r,
		&identity.Claims{RunID: st.run.ID, Sub: mpOwner, SPIFFEID: "spiffe://wardyn.local/run"}, h.broker.minted, g.ID, &st.run)
	if !handled || w.Code != http.StatusServiceUnavailable || !strings.Contains(w.Body.String(), `"reason":"`+reasonSinkStoreUnavailable+`"`) {
		t.Fatalf("resolve = handled %v %d %s, want 503 %s", handled, w.Code, w.Body.String(), reasonSinkStoreUnavailable)
	}
}

// The provider subscription arm answers 503 for a grant list that could not be read.
func TestProviderSubscriptionSink_GrantListErrorIsStoreUnavailable(t *testing.T) {
	h, st, _ := subHarness(t, subProvider("claude"))
	if _, ok := dispatchSub(h, st, &types.RunPolicySpec{}, map[string]string{}, nil); !ok {
		t.Fatal("dispatch failed")
	}
	g := st.grants[0]
	var scope struct {
		SecretName string `json:"secret_name"`
	}
	_ = json.Unmarshal(g.Spec.Scope, &scope)
	minted := broker.Minted{Kind: types.GrantAPIKey, JTI: "jti-sub", Injection: &egress.InjectionRule{
		Host: "api.anthropic.com", Header: "Authorization", SecretName: scope.SecretName, Format: "Bearer %s",
	}}
	h.srv.cfg.Store = grantListFailsStore{h.srv.cfg.Store}
	w := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodGet, "/api/v1/internal/injection/"+g.ID.String(), nil)
	handled := h.srv.resolveProviderSubscriptionInjection(w, r,
		&identity.Claims{RunID: st.run.ID, Sub: st.run.CreatedBy, SPIFFEID: "spiffe://wardyn.local/run"}, minted, g.ID)
	if !handled || w.Code != http.StatusServiceUnavailable || !strings.Contains(w.Body.String(), `"reason":"`+reasonSinkStoreUnavailable+`"`) {
		t.Fatalf("resolve = handled %v %d %s, want 503 %s", handled, w.Code, w.Body.String(), reasonSinkStoreUnavailable)
	}
}

func TestResolveADOInjection_GrantListErrorIsStoreUnavailable(t *testing.T) {
	rf := newADOResolveFixture(t)
	rf.srv.cfg.Store = grantListFailsStore{rf.srv.cfg.Store}

	w := rf.resolve(t, rf.subject, "dev.azure.com")
	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("resolve = %d %s, want 503", w.Code, w.Body.String())
	}
	if d := rf.failureReason(t); d["reason"] != reasonSinkStoreUnavailable {
		t.Errorf("reason = %v, want %s", d["reason"], reasonSinkStoreUnavailable)
	}
}

// A renewal can swap in a newer stored session than the one the first read
// saw. The AWS CLI row's whole pin is asked of the session actually served, not
// only its region.
func TestResolveAWSSSOInjection_CLIRenewalReplacementMustKeepThePin(t *testing.T) {
	for _, tc := range []struct {
		name    string
		edit    func(*awsSSOBlob)
		code    int
		reason  string
		wantTok string
	}{
		{"a same-region session for another role", func(b *awsSSOBlob) { b.RoleName = "Admin" }, http.StatusForbidden, reasonScopeChanged, ""},
		{"a session that keeps the whole pin", func(*awsSSOBlob) {}, http.StatusOK, "", "the-renewed-sessions-token"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			live := cliAWSRowDef()
			f, _ := cliResolveFixture(t, cliSnapshot(subOwner), &live, true)
			due := cliAWSBlob()
			due.ExpiresAt = time.Now().Add(time.Minute).UTC() // inside the skew: the renewal locks and re-reads
			due.RefreshToken = "refresh-token-of-the-first-session"
			due.ClientID, due.ClientSecret = "cid", "csec"
			due.RegistrationExpiresAt = time.Now().Add(30 * 24 * time.Hour).UTC()
			putCLIBlobIn(t, f, subOwner, due)

			aws := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				t.Error("the first session's refresh token was redeemed; the renewal's re-read should have found the other session")
				w.WriteHeader(http.StatusInternalServerError)
			}))
			defer aws.Close()
			f.srv.cfg.AWSSSOEndpointOverride = aws.URL
			f.brk.setHost(ssoPortalHost(cliAWSRow().SSORegion, aws.URL))

			replaced := cliAWSBlob()
			replaced.AccessToken = "the-renewed-sessions-token"
			tc.edit(&replaced)
			name := cliSecretName(cliAWSID, providerSSOPart)
			var reads atomic.Int32
			hook := func(got string) {
				if got == name && reads.Add(1) == 1 { // after the resolve's own read, before the renewal's
					putCLIBlobIn(t, f, subOwner, replaced)
				}
			}
			f.srv.cfg.Secrets = hookedSecrets{Store: f.secrets, afterGet: &hook}

			w := f.resolve(t)
			if n := reads.Load(); n < 2 {
				t.Fatalf("the session was read %d time(s), want the renewal's re-read too; code = %d", n, w.Code)
			}
			if w.Code != tc.code {
				t.Fatalf("resolve = %d %s, want %d", w.Code, w.Body.String(), tc.code)
			}
			if tc.code == http.StatusOK {
				var resp types.ResolvedInjection
				if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil || resp.Value != tc.wantTok {
					t.Fatalf("resolve = %+v (%v), want the replacement's token", resp, err)
				}
				return
			}
			if reasonOf(t, w) != tc.reason || strings.Contains(w.Body.String(), replaced.AccessToken) {
				t.Errorf("refusal = %s, want reason %s and no token", w.Body.String(), tc.reason)
			}
			if f.audit.has("secret.read", "success") {
				t.Error("a refused resolve recorded a successful read")
			}
		})
	}
}

// The AWS sink answers its own header and the bare token whatever header and
// format the grant's rule carries.
func TestResolveAWSSSOInjection_AnswersOneWireShapeWhateverTheGrantAuthored(t *testing.T) {
	f := newReauthFixture(t, nil)
	f.putBlob(t, "alice@example.com", liveSSOBlob())
	f.brk.minted.Injection.Header, f.brk.minted.Injection.Format = "X-Other", "Bearer %s"

	w := f.resolve(t)
	if w.Code != http.StatusOK {
		t.Fatalf("resolve = %d %s, want 200", w.Code, w.Body.String())
	}
	var resp types.ResolvedInjection
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if resp.Header != awsSSOInjectHeader || resp.Value != reauthToken {
		t.Errorf("answer = %q %q, want %q and the bare token", resp.Header, resp.Value, awsSSOInjectHeader)
	}
}

// A once approval is spent by the resolve that hands the token out, so a resolve
// whose token masking cannot record spends nothing and the approval stays free
// for the retry.
func TestADOCapability_OnceIsNotSpentWhenMaskingRefuses(t *testing.T) {
	f := newADOCapFixture(t)
	a := pendingID(t, f.ask(t, adoscope.CapPR, types.FirstUseWaitForReview, uuid.Nil, prPath), adoCapabilityPendingState)
	f.decide(t, a, types.ApprovalApproved, types.ScopeOnce)
	f.srv.cfg.MaskRegistry.SetBackend(&gapCovMaskBackend{putRunErr: errors.New("mask store down")})

	w := f.ask(t, adoscope.CapPR, types.FirstUseWaitForReview, a, prPath)
	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("resolve = %d %s, want 503", w.Code, w.Body.String())
	}
	if jti := f.row(a).MintedJTI; jti != "" {
		t.Errorf("the once approval was spent (minted_jti %q) by a resolve that handed out nothing", jti)
	}

	f.srv.cfg.MaskRegistry.SetBackend(&gapCovMaskBackend{})
	granted(t, f.ask(t, adoscope.CapPR, types.FirstUseWaitForReview, a, prPath))
	if f.row(a).MintedJTI == "" {
		t.Error("the retry did not spend the approval")
	}
}

// Concurrent cold resolves for one sign-in share one redemption: each caller
// that waited on the redemption lock finds the key the first filled. A fresh
// ask still redeems.
func TestADOEntraAccessFor_ConcurrentColdResolvesShareOneRedemption(t *testing.T) {
	rf := newADOResolveFixture(t)
	var issued atomic.Int32
	rf.fake.OnIssue(func(entrafake.IssuedToken) { issued.Add(1) })

	const callers = 8
	var wg sync.WaitGroup
	tokens := make([]string, callers)
	errs := make([]error, callers)
	for i := range callers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			a, err := rf.srv.adoEntraAccessFor(context.Background(), rf.cfg, rf.subject, nil, false)
			tokens[i], errs[i] = a.AccessToken, err
		}()
	}
	wg.Wait()
	for i := range callers {
		if errs[i] != nil || tokens[i] == "" || tokens[i] != tokens[0] {
			t.Fatalf("caller %d: token %q err %v, want the one shared token %q", i, tokens[i], errs[i], tokens[0])
		}
	}
	if n := issued.Load(); n != 1 {
		t.Fatalf("redemptions = %d, want 1 shared by %d concurrent cold resolves", n, callers)
	}
	if _, err := rf.srv.adoEntraAccessFor(context.Background(), rf.cfg, rf.subject, nil, true); err != nil {
		t.Fatal(err)
	}
	if n := issued.Load(); n != 2 {
		t.Errorf("redemptions after a fresh ask = %d, want 2", n)
	}
}
