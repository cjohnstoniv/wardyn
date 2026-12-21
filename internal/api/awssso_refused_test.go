// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/cjohnstoniv/wardyn/internal/store"
)

func TestAWSSSOBlobRenewable_RequiresTheRegistrationPair(t *testing.T) {
	now := awsSSOTestFixedNow
	full := awsSSOBlob{RefreshToken: "rt", ClientID: "cid", ClientSecret: "csec", RegistrationExpiresAt: now.Add(time.Hour)}
	for name, tc := range map[string]struct {
		edit func(*awsSSOBlob)
		want bool
	}{
		"refresh token and pair":   {func(*awsSSOBlob) {}, true},
		"no client id":             {func(b *awsSSOBlob) { b.ClientID = "" }, false},
		"no client secret":         {func(b *awsSSOBlob) { b.ClientSecret = "" }, false},
		"no pair at all":           {func(b *awsSSOBlob) { b.ClientID, b.ClientSecret = "", "" }, false},
		"no refresh token":         {func(b *awsSSOBlob) { b.RefreshToken = "" }, false},
		"registration lapsed":      {func(b *awsSSOBlob) { b.RegistrationExpiresAt = now.Add(-time.Second) }, false},
		"zero registration expiry": {func(b *awsSSOBlob) { b.RegistrationExpiresAt = time.Time{} }, true},
	} {
		b := full
		tc.edit(&b)
		if got := b.renewable(now); got != tc.want {
			t.Errorf("%s: renewable = %v, want %v", name, got, tc.want)
		}
	}
}

// A refresh token stored without the client registration CreateToken needs
// beside it is never sent to AWS: that call can only answer invalid_request, and
// a door keyed on that answer would loop (sign in, works, next renewal refused).
// The token in hand is served until it expires, then the sign-in door opens.
func TestAWSSSORefresh_PairlessBlobNeverCallsAWS(t *testing.T) {
	s, _, blob := ssoRefreshServer(t)
	blob.ClientID, blob.ClientSecret = "", ""
	calls := fakeOIDC(t, func(w http.ResponseWriter, _ map[string]string, _ int) {
		w.WriteHeader(http.StatusBadRequest)
		_ = json.NewEncoder(w).Encode(map[string]any{"error": "invalid_request"})
	})

	blob.ExpiresAt = awsSSOTestFixedNow.Add(5 * time.Minute) // inside the skew window, not expired
	storeSSOBlob(t, s, blob)
	if _, failure := ssoDispatch(s); failure != "" {
		t.Fatalf("unexpired pair-less blob: refusal %q, want its token served", failure)
	}

	blob.ExpiresAt = awsSSOTestFixedNow.Add(-time.Minute)
	storeSSOBlob(t, s, blob)
	_, d, err := s.providerBedrockRefusal(context.Background(), awsSSOTestProvider(), "claude-code", awsSSOTestOwner, true)
	if err != nil || !d.credential || d.msg != ssoSpentRefusal {
		t.Fatalf("expired pair-less blob: denial %+v err %v, want the not-signed-in sign-in door", d, err)
	}
	if got := calls.Load(); got != 0 {
		t.Fatalf("CreateToken calls = %d, want 0", got)
	}
}

func TestCreateAWSSSOToken_RefusalClasses(t *testing.T) {
	for _, tc := range []struct {
		status      int
		code, desc  string
		spent       bool
		refused     bool
		wantRefusal string
	}{
		{status: 400, code: "invalid_grant", spent: true},
		{status: 400, code: "invalid_client", spent: true},
		{status: 400, code: "invalid_request", desc: "a required parameter might be missing", refused: true,
			wantRefusal: "invalid_request: a required parameter might be missing"},
		{status: 400, code: "access_denied", refused: true, wantRefusal: "access_denied"},
		{status: 400, code: "invalid_scope", refused: true, wantRefusal: "invalid_scope"},
		{status: 400, code: "unsupported_grant_type", refused: true, wantRefusal: "unsupported_grant_type"},
		{status: 400, code: "slow_down"},
		{status: 400, code: "authorization_pending"},
		{status: 500, code: "server_error"},
		{status: 503, code: "invalid_request"},
		{status: 502},
	} {
		s, _, blob := ssoRefreshServer(t)
		fakeOIDC(t, func(w http.ResponseWriter, _ map[string]string, _ int) {
			w.WriteHeader(tc.status)
			_ = json.NewEncoder(w).Encode(map[string]any{"error": tc.code, "error_description": tc.desc})
		})
		_, err := s.createAWSSSOToken(context.Background(), blob)
		refused, isRefused := awsSSORefusal(err)
		if err == nil || errors.Is(err, errAWSSSOCredentialSpent) != tc.spent || isRefused != tc.refused {
			t.Errorf("%d %q: err %v, want spent=%v refused=%v", tc.status, tc.code, err, tc.spent, tc.refused)
			continue
		}
		if isRefused && refused.detail() != tc.wantRefusal {
			t.Errorf("%d %q: detail %q, want %q", tc.status, tc.code, refused.detail(), tc.wantRefusal)
		}
	}
}

// A coded refusal with nothing left to serve opens the console's sign-in door
// (model_credential), names AWS's answer, keeps the stored blob and is not
// retried; a transient answer keeps today's "launch again" refusal.
func TestAWSSSORefresh_RefusedOpensTheSignInDoor(t *testing.T) {
	s, audit, blob := ssoRefreshServer(t)
	calls := fakeOIDC(t, func(w http.ResponseWriter, _ map[string]string, _ int) {
		w.WriteHeader(http.StatusBadRequest)
		_ = json.NewEncoder(w).Encode(map[string]any{"error": "invalid_request", "error_description": "Invalid request"})
	})

	_, d, err := s.providerBedrockRefusal(context.Background(), awsSSOTestProvider(), "claude-code", awsSSOTestOwner, true)
	want := connectDenial("bedrock-sso", fmt.Sprintf(mpBRRefused, "invalid_request: Invalid request", fmt.Sprintf(mpBRRefusedAge, "60 minutes")))
	if err != nil || d != want {
		t.Fatalf("denial %+v err %v, want %+v", d, err, want)
	}
	if got := calls.Load(); got != 1 {
		t.Errorf("CreateToken calls = %d, want 1 (a refusal is not retried)", got)
	}
	if s.awsSSOTokenSpent(awsSSOTokenFingerprint(blob.RefreshToken)) {
		t.Error("a refusal marked the refresh token spent")
	}
	if stored := storedSSOBlob(t, s); stored.RefreshToken != blob.RefreshToken || stored.ClientSecret != blob.ClientSecret {
		t.Errorf("a refusal changed the stored blob: %+v", stored)
	}
	rows := audit.find("harness.credential.refresh")
	if len(rows) != 1 {
		t.Fatalf("refresh rows = %d, want 1", len(rows))
	}
	var data map[string]any
	if json.Unmarshal(rows[0].Data, &data) != nil || data["code"] != "invalid_request" || data["description"] != "Invalid request" || data["spent"] != false {
		t.Errorf("refresh row data = %s, want code, description and spent:false", rows[0].Data)
	}

	transient, _, _ := ssoRefreshServer(t)
	fakeOIDC(t, func(w http.ResponseWriter, _ map[string]string, _ int) {
		w.WriteHeader(http.StatusInternalServerError)
		_ = json.NewEncoder(w).Encode(map[string]any{"error": "server_error"})
	})
	if _, d, _ := transient.providerBedrockRefusal(context.Background(), awsSSOTestProvider(), "claude-code", awsSSOTestOwner, true); d.credential || d.msg != ssoRenewalRefusal {
		t.Errorf("transient denial %+v, want the launch-again refusal", d)
	}
}

func TestAWSSSORefresh_RefusedWhileValidServesTheToken(t *testing.T) {
	s, _, _ := ssoRefreshServer(t)
	blob := putAWSSSOBlob(t, s, awsSSOTestFixedNow.Add(5*time.Minute))
	fakeOIDC(t, func(w http.ResponseWriter, _ map[string]string, _ int) {
		w.WriteHeader(http.StatusBadRequest)
		_ = json.NewEncoder(w).Encode(map[string]any{"error": "access_denied"})
	})
	got, failure := s.refreshAWSSSOBlob(context.Background(), awsSSOTestScope(), blob)
	if failure != "" || got.AccessToken != blob.AccessToken {
		t.Fatalf("failure %q token %q, want the still-valid token served", failure, got.AccessToken)
	}
}

func TestAWSSSOErrorDescription_IsBoundedAndCarriesNoSecret(t *testing.T) {
	blob := awsSSOBlob{AccessToken: "at-123", RefreshToken: "rt-456", ClientSecret: "cs-789"}
	if got := awsSSOErrorDescription("bad token rt-456 sent", blob); got != "" {
		t.Errorf("a description naming the refresh token kept %q", got)
	}
	if got := awsSSOErrorDescription("line\none\x1b[31m", blob); got != "line one [31m" {
		t.Errorf("control characters kept: %q", got)
	}
	if got := awsSSOErrorDescription(strings.Repeat("é", 300), blob); len(got) > awsSSODescriptionMax {
		t.Errorf("description length %d, want at most %d", len(got), awsSSODescriptionMax)
	}
}

// A mid-run hold raised by a coded refusal names it `refused`: a fix (sign in)
// different from `unavailable`'s (wait).
func TestResolveAWSSSOInjection_RefusedRenewalIsAuditedRefused(t *testing.T) {
	f := newReauthFixture(t, nil)
	b := liveSSOBlob()
	b.RefreshToken = "refresh-token-aws-refuses"
	b.ExpiresAt = time.Now().Add(-time.Hour).UTC()
	b.ClientID, b.ClientSecret = "cid", "csec"
	b.RegistrationExpiresAt = time.Now().Add(30 * 24 * time.Hour).UTC()
	f.putBlob(t, "alice@example.com", b)

	oidc := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"error":"invalid_request","error_description":"Invalid request"}`))
	}))
	defer oidc.Close()
	f.srv.cfg.AWSSSOEndpointOverride = oidc.URL
	f.st.grants[0].Spec.Scope = reauthSnapshotScope(t, "alice@example.com", reauthRegion, "111122223333", "WardynAgent")
	f.brk.setHost(ssoPortalHost(reauthRegion, oidc.URL))

	if w := f.resolve(t); w.Code != http.StatusLocked {
		t.Fatalf("resolve: code = %d, want 423; body=%s", w.Code, w.Body.String())
	}
	for _, ev := range f.audit.events() {
		var d map[string]any
		if ev.Action == "credential.reauth.request" && json.Unmarshal(ev.Data, &d) == nil {
			if d["reason"] != awsSSOReauthReasonRefused {
				t.Fatalf("raise reason = %v, want %q", d["reason"], awsSSOReauthReasonRefused)
			}
			return
		}
	}
	t.Fatal("no credential.reauth.request row")
}

// A refused, non-spent session must read the same everywhere: once its access
// token has expired the readiness grade is expired_signin (the banner and the
// Settings chip key on it), Review refuses with the same sign-in door dispatch
// does, and a fresh sign-in, which carries a new refresh token, clears it.
func TestAWSSSORefused_GradesSignedOutUntilASignIn(t *testing.T) {
	s, audit, blob := ssoRefreshServer(t)
	answer := map[string]any{"error": "invalid_request", "error_description": "Invalid request"}
	fakeOIDC(t, func(w http.ResponseWriter, _ map[string]string, _ int) {
		if answer["error"] != nil {
			w.WriteHeader(http.StatusBadRequest)
		}
		_ = json.NewEncoder(w).Encode(answer)
	})
	ctx, p := context.Background(), awsSSOTestProvider()
	want := connectDenial(p.ID, fmt.Sprintf(mpBRRefused, "invalid_request: Invalid request", fmt.Sprintf(mpBRRefusedAge, "60 minutes")))
	grade := func() SetupProviderAccess {
		var row SetupProviderAccess
		s.gradeProviderBedrockSSO(ctx, &row, p, awsSSOTestOwner)
		return row
	}

	if _, d, _ := s.providerBedrockRefusal(ctx, p, "claude-code", awsSSOTestOwner, true); d != want {
		t.Fatalf("dispatch denial %+v, want %+v", d, want)
	}
	if row := grade(); row.State != modelAccessExpiredSignin || row.Action != modelAccessSignInAction {
		t.Errorf("grade after a refusal = %q / %q, want expired_signin with the sign-in action", row.State, row.Action)
	}
	// Review reads the mark, which keeps AWS's answer but not when it came, so it names no age.
	reviewWant := connectDenial(p.ID, fmt.Sprintf(mpBRRefused, "invalid_request: Invalid request", ""))
	if _, d, _ := s.providerBedrockRefusal(ctx, p, "claude-code", awsSSOTestOwner, false); d != reviewWant {
		t.Errorf("Review denial %+v, want the dispatch's answer without its age %+v", d, reviewWant)
	}
	var data map[string]any
	if rows := audit.find("harness.credential.refresh"); len(rows) != 1 || json.Unmarshal(rows[0].Data, &data) != nil || data["registration"] != "present" || data["signed_in_sec"] != float64(3600) {
		t.Errorf("refresh rows = %+v, want one carrying registration: present and signed_in_sec: 3600", rows)
	}

	// Expired but renewable on purpose: only a mark keyed by the refresh token
	// leaves this one live and passing Review.
	fresh := blob
	fresh.RefreshToken = "a-new-sign-ins-refresh-token"
	storeSSOBlob(t, s, fresh)
	if !fresh.expired(awsSSOTestFixedNow) || !fresh.renewable(awsSSOTestFixedNow) {
		t.Fatal("the fresh blob must be expired and renewable")
	}
	if row := grade(); row.State != modelAccessLive {
		t.Errorf("grade after a fresh sign-in = %q, want live", row.State)
	}
	if _, d, _ := s.providerBedrockRefusal(ctx, p, "claude-code", awsSSOTestOwner, false); d.msg != "" {
		t.Errorf("Review after a fresh sign-in refused: %+v", d)
	}

	// A later renewal AWS accepts clears the mark on the same refresh token.
	storeSSOBlob(t, s, blob)
	answer = map[string]any{"accessToken": "renewed-access-token-abcdefghij", "expiresIn": 3600}
	if _, d, _ := s.providerBedrockRefusal(ctx, p, "claude-code", awsSSOTestOwner, true); d.msg != "" {
		t.Fatalf("renewal after AWS recovered refused: %+v", d)
	}
	if _, marked := s.awsSSORefusedFor(blob); marked {
		t.Error("a successful renewal left the refused mark in place")
	}
}

func TestAWSSSOBlobLastUsable_PairlessIsTheAccessTokensExpiry(t *testing.T) {
	b := awsSSOBlob{RefreshToken: "rt", ExpiresAt: awsSSOTestFixedNow, RegistrationExpiresAt: awsSSOTestFixedNow.Add(90 * 24 * time.Hour)}
	if got := b.lastUsable(); !got.Equal(b.ExpiresAt) {
		t.Errorf("pair-less lastUsable = %v, want the access token's expiry %v", got, b.ExpiresAt)
	}
	b.ClientID, b.ClientSecret = "cid", "csec"
	if got := b.lastUsable(); !got.Equal(b.RegistrationExpiresAt) {
		t.Errorf("lastUsable with the pair = %v, want the registration's expiry", got)
	}
}

// A refused session that still has a valid token inside the refresh skew is
// `expiring` until its own expiry (dispatch serves it until then), as a spent one is.
func TestAWSSSOCredentialState_RefusedInsideTheSkewIsExpiring(t *testing.T) {
	now := awsSSOTestFixedNow
	b := awsSSOBlob{RefreshToken: "rt", ClientID: "cid", ClientSecret: "csec",
		ExpiresAt: now.Add(5 * time.Minute), RegistrationExpiresAt: now.Add(90 * 24 * time.Hour)}
	if got := awsSSOCredentialState(b, true, false, true, now, awsSSORefreshSkew); got != modelAccessExpiring {
		t.Errorf("refused inside the skew = %q, want expiring", got)
	}
	if got := modelAccessDeadline(b, true, false, true, now, awsSSORefreshSkew); got != b.ExpiresAt.UTC().Format(time.RFC3339) {
		t.Errorf("refused deadline = %q, want the access token's own expiry", got)
	}
	if got := awsSSOCredentialState(b, true, false, false, now, awsSSORefreshSkew); got != modelAccessLive {
		t.Errorf("the same blob unrefused = %q, want live", got)
	}
}

func TestAWSSSORefusedMarksAreBounded(t *testing.T) {
	s := &Server{}
	for i := range awsSSORefusedMax + 10 {
		s.markAWSSSORefused(context.Background(), fmt.Sprintf("fp-%d", i), "", "invalid_request")
	}
	if n := len(s.ssoRefreshRefused); n != awsSSORefusedMax {
		t.Fatalf("refused marks = %d, want the bound %d", n, awsSSORefusedMax)
	}
	last := fmt.Sprintf("fp-%d", awsSSORefusedMax+9)
	if s.ssoRefreshRefused[last] != "invalid_request" {
		t.Error("the newest refusal was evicted")
	}
	s.markAWSSSORefused(context.Background(), last, "", "access_denied")
	if n := len(s.ssoRefreshRefused); n != awsSSORefusedMax || s.ssoRefreshRefused[last] != "access_denied" {
		t.Errorf("re-marking a known token: %d marks, detail %q; want no eviction and the new detail", n, s.ssoRefreshRefused[last])
	}
}

// The sign-in's age reads in the unit a session duration is set in, and a sign-in of unknown time names none.
func TestAWSSSORefusedState(t *testing.T) {
	for d, want := range map[time.Duration]string{
		30 * time.Second: "a minute", 15 * time.Minute: "15 minutes", 119 * time.Minute: "119 minutes",
		8 * time.Hour: "8 hours", 7 * 24 * time.Hour: "7 days",
	} {
		if got := awsSSOSignInAge(d); got != want {
			t.Errorf("awsSSOSignInAge(%v) = %q, want %q", d, got, want)
		}
	}
	s := &Server{cfg: Config{Now: func() time.Time { return awsSSOTestFixedNow }}}
	if got, want := s.awsSSORefusedState("invalid_request", time.Time{}), fmt.Sprintf(mpBRRefused, "invalid_request", ""); got != want {
		t.Errorf("unknown sign-in time: %q, want %q", got, want)
	}
	got := s.awsSSORefusedState("invalid_request", awsSSOTestFixedNow.Add(-15*time.Minute))
	if want := fmt.Sprintf(mpBRRefused, "invalid_request", fmt.Sprintf(mpBRRefusedAge, "15 minutes")); got != want {
		t.Errorf("state = %q, want %q", got, want)
	}
}

// stalledAWSSSOMarkStore answers neither mark read until the read's context ends, and records, per read, whether
// it ran with a deadline and the error it ended with.
type stalledAWSSSOMarkStore struct {
	store.Store
	reads map[string]stalledMarkRead
}

type stalledMarkRead struct {
	deadline bool
	err      error
}

func (st *stalledAWSSSOMarkStore) stall(ctx context.Context, read string) error {
	_, ok := ctx.Deadline()
	<-ctx.Done()
	st.reads[read] = stalledMarkRead{deadline: ok, err: ctx.Err()}
	return ctx.Err()
}

func (*stalledAWSSSOMarkStore) MarkAWSSSOTokenRefused(context.Context, string, string, string, time.Time) error {
	return nil
}

func (st *stalledAWSSSOMarkStore) AWSSSOTokenRefused(ctx context.Context, _ string) (string, bool, error) {
	return "", false, st.stall(ctx, "refused")
}

func (*stalledAWSSSOMarkStore) ClearAWSSSOTokenRefused(context.Context, string) error { return nil }

func (*stalledAWSSSOMarkStore) PruneAWSSSORefusedTokens(context.Context, time.Time) (int, error) {
	return 0, nil
}

func (*stalledAWSSSOMarkStore) MarkAWSSSOTokenSpent(context.Context, string, string, time.Time) error {
	return nil
}

func (*stalledAWSSSOMarkStore) PruneAWSSSOSpentTokens(context.Context, time.Time) (int, error) {
	return 0, nil
}

func (st *stalledAWSSSOMarkStore) AWSSSOTokenSpent(ctx context.Context, _ string) (bool, error) {
	return false, st.stall(ctx, "spent")
}

// A store that never answers ends both mark reads at awsSSOMarkReadTimeout, as a failed read: not refused and
// not spent for that call, with nothing memoized, instead of holding the caller until the daemon stops.
func TestAWSSSOMarkReads_StalledStoreEndsAtTheTimeout(t *testing.T) {
	prev := awsSSOMarkReadTimeout
	awsSSOMarkReadTimeout = 20 * time.Millisecond
	t.Cleanup(func() { awsSSOMarkReadTimeout = prev })
	st := &stalledAWSSSOMarkStore{reads: map[string]stalledMarkRead{}}
	s := &Server{cfg: Config{Store: st, BaseCtx: context.Background()}}
	blob := awsSSOBlob{RefreshToken: "rt-stalled"}
	done := make(chan struct{})
	go func() {
		defer close(done)
		if _, refused := s.awsSSORefusedFor(blob); refused {
			t.Error("a stalled refused read answered refused")
		}
		if s.awsSSOTokenSpent(awsSSOTokenFingerprint(blob.RefreshToken)) {
			t.Error("a stalled spent read answered spent")
		}
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("a mark read on a stalled store did not end at its timeout")
	}
	for _, read := range []string{"refused", "spent"} {
		got, ran := st.reads[read]
		if !ran || !got.deadline || !errors.Is(got.err, context.DeadlineExceeded) {
			t.Errorf("%s read: ran=%v deadline=%v err=%v; want it run with a deadline and ended by it", read, ran, got.deadline, got.err)
		}
	}
	if _, known := s.ssoRefreshSpent[awsSSOTokenFingerprint(blob.RefreshToken)]; known {
		t.Error("a timed-out spent read was memoized")
	}
}
