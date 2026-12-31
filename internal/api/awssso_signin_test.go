// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/auth/oidc"
	"github.com/cjohnstoniv/wardyn/internal/awssso"
	"github.com/cjohnstoniv/wardyn/internal/secretstore"
	"github.com/cjohnstoniv/wardyn/internal/types"
	"github.com/cjohnstoniv/wardyn/test/awsssofake"
)

// tokenFaults answers the fake's next CreateToken calls with these AWS error
// types, in order; "" lets one through.
type tokenFaults struct {
	mu    sync.Mutex
	codes []string
}

func (f *tokenFaults) add(codes ...string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.codes = append(f.codes, codes...)
}

func (f *tokenFaults) next() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.codes) == 0 {
		return ""
	}
	c := f.codes[0]
	f.codes = f.codes[1:]
	return c
}

// signInClock is the server's clock, moved by the test.
type signInClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *signInClock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *signInClock) step(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

type serverSignIn struct {
	srv    *Server
	st     *signInStore
	audit  *memAudit
	sec    *memSecrets
	fake   *awsssofake.Server
	faults *tokenFaults
	clk    *signInClock
	p      types.ModelProvider
	member *http.Cookie
	door   string // the sign-in path; the provider's when empty

	mu        sync.Mutex
	bodies    []string // every answer, for the leak check
	rolesHook func()   // run before the fake answers ListAccountRoles
}

func (e *serverSignIn) keep(body string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.bodies = append(e.bodies, body)
}

func (e *serverSignIn) onRoles(f func()) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.rolesHook = f
}

// newServerSignIn is a server sign-in for p against the AWS fake, as the
// member, with WARDYN_AWS_SIGNIN=server.
func newServerSignIn(t *testing.T, p types.ModelProvider) *serverSignIn {
	t.Helper()
	site := credentialSite(p)
	e := &serverSignIn{p: site.ModelProviders.Providers[0]}
	e.srv, e.st, e.audit, e.sec = signInFixture(t, nil, site)
	e.wireAWS(t)
	return e
}

// wireAWS points e's server at a fresh AWS fake, on a clock the test moves.
func (e *serverSignIn) wireAWS(t *testing.T) {
	t.Helper()
	e.faults, e.clk = &tokenFaults{}, &signInClock{t: time.Now().UTC()}
	fake, h := awsssofake.NewHandler()
	e.fake = fake
	aws := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/token" {
			if code := e.faults.next(); code != "" {
				w.Header().Set("Content-Type", "application/json")
				w.Header().Set("x-amzn-errortype", code)
				status := http.StatusBadRequest
				if code == "InternalServerException" {
					status = http.StatusInternalServerError
				}
				w.WriteHeader(status)
				_, _ = w.Write([]byte(`{"error":"fault"}`))
				return
			}
		}
		if r.URL.Path == "/assignment/roles" {
			e.mu.Lock()
			hook := e.rolesHook
			e.mu.Unlock()
			if hook != nil {
				hook()
			}
		}
		h.ServeHTTP(w, r)
	}))
	t.Cleanup(aws.Close)
	e.srv.cfg.AWSSignInServer = true
	e.srv.cfg.AWSSSOEndpointOverride = aws.URL
	e.srv.cfg.Now = e.clk.now
	e.member = ssoSession(t, "sub-member", "member@corp.example", oidc.RoleUser)
}

func (e *serverSignIn) path() string {
	if e.door != "" {
		return e.door
	}
	return "/api/v1/model-providers/" + e.p.ID + "/sign-in"
}

// start POSTs a sign-in and returns its answer.
func (e *serverSignIn) start(t *testing.T) awsSignInReply {
	t.Helper()
	w := doSSO(t, e.srv, http.MethodPost, e.path(), e.member, "{}")
	e.keep(w.Body.String())
	var got awsSignInReply
	if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &got) != nil || got.Flow != "server" || got.SignInID == "" ||
		got.State != awsSignInWaiting || got.UserCode == "" || got.VerificationURL == "" || got.IntervalSeconds < 1 {
		t.Fatalf("start = %d %s, want 200 waiting with a link and code", w.Code, w.Body.String())
	}
	return got
}

// poll moves the clock past the interval and GETs id as sess.
func (e *serverSignIn) poll(t *testing.T, sess *http.Cookie, id string) (awsSignInReply, *httptest.ResponseRecorder) {
	t.Helper()
	e.clk.step(10 * time.Second)
	w := doSSO(t, e.srv, http.MethodGet, e.path()+"?sign_in="+id, sess, "")
	e.keep(w.Body.String())
	var got awsSignInReply
	_ = json.Unmarshal(w.Body.Bytes(), &got)
	return got, w
}

func (e *serverSignIn) choose(t *testing.T, id, account, role string) *httptest.ResponseRecorder {
	t.Helper()
	body, _ := json.Marshal(map[string]string{"sign_in_id": id, "account_id": account, "role_name": role})
	w := doSSO(t, e.srv, http.MethodPost, e.path()+"/choice", e.member, string(body))
	e.keep(w.Body.String())
	return w
}

// assertNoLeak fails when any answer e saw or any audit row carries one of
// secrets: the device code, the client secret, a token.
func (e *serverSignIn) assertNoLeak(t *testing.T, secrets ...string) {
	t.Helper()
	e.mu.Lock()
	seen := append([]string(nil), e.bodies...)
	e.mu.Unlock()
	for _, ev := range e.audit.rows {
		seen = append(seen, ev.Target+string(ev.Data))
	}
	for _, b := range seen {
		for _, s := range secrets {
			if s != "" && strings.Contains(b, s) {
				t.Fatalf("an answer or audit row carries a secret: %s", b)
			}
		}
	}
}

// held reports whether the member holds the session and a pending record.
func (e *serverSignIn) held() (session, pending bool) {
	memSecretsMu.Lock()
	defer memSecretsMu.Unlock()
	for _, rows := range e.sec.owned {
		_, s := rows[providerSecretName(e.p.UID, providerSSOPart)]
		_, p := rows[providerSecretName(e.p.UID, providerSSOPendingPart)]
		session, pending = session || s, pending || p
	}
	return session, pending
}

// sessionOwner is the owner whose namespace holds the stored session.
func (e *serverSignIn) sessionOwner(t *testing.T) string {
	t.Helper()
	memSecretsMu.Lock()
	defer memSecretsMu.Unlock()
	for owner, rows := range e.sec.owned {
		if _, ok := rows[providerSecretName(e.p.UID, providerSSOPart)]; ok {
			return owner
		}
	}
	t.Fatal("no session stored")
	return ""
}

// pendingRecord reads the member's pending sign-in from the store.
func (e *serverSignIn) pendingRecord(t *testing.T) awsSignInPending {
	t.Helper()
	memSecretsMu.Lock()
	defer memSecretsMu.Unlock()
	for _, rows := range e.sec.owned {
		if raw, ok := rows[providerSecretName(e.p.UID, providerSSOPendingPart)]; ok {
			var rec awsSignInPending
			if err := json.Unmarshal(raw, &rec); err != nil {
				t.Fatal(err)
			}
			return rec
		}
	}
	t.Fatal("no pending sign-in stored")
	return awsSignInPending{}
}

func pinnedTo(account, role string) types.ModelProvider {
	p := ssoProvider()
	p.Bedrock.SSOAccountID, p.Bedrock.SSORoleName = account, role
	return p
}

func auditKeys(t *testing.T, ev types.AuditEvent) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(ev.Data, &m); err != nil {
		t.Fatalf("%s data: %v", ev.Action, err)
	}
	return m
}

// Approved, the session is stored under the provider's own name in the
// member's namespace, the pending record is gone, and no answer and no audit
// row carries the device code, the client secret or a token.
func TestAWSServerSignIn_ApproveStores(t *testing.T) {
	e := newServerSignIn(t, pinnedTo("111111111111", "AdministratorAccess"))
	got := e.start(t)
	rec := e.pendingRecord(t)
	if st, w := e.poll(t, e.member, got.SignInID); st.State != awsSignInWaiting {
		t.Fatalf("before approval = %s, want waiting", w.Body.String())
	}
	e.fake.Approve()
	st, w := e.poll(t, e.member, got.SignInID)
	if st.State != awsSignInDone {
		t.Fatalf("after approval = %d %s, want done", w.Code, w.Body.String())
	}
	if session, pending := e.held(); !session || pending {
		t.Fatalf("stored session %v, pending left %v; want the session and no pending record", session, pending)
	}
	blob, found, err := e.srv.readAWSSSOBlob(context.Background(), chosenProvider{provider: e.p, owner: e.sessionOwner(t)}.awsScope())
	if err != nil || !found || blob.SignInID != got.SignInID || blob.SourceRunID != "" || blob.AccountID != "111111111111" || blob.RefreshToken == "" {
		t.Fatalf("stored blob = %+v, %v, %v", blob, found, err)
	}
	// Another person naming the finished sign-in's id reads none, not done.
	if other, w := e.poll(t, ssoSession(t, "sub-other", "other@corp.example", oidc.RoleUser), got.SignInID); other.State != awsSignInNone {
		t.Fatalf("another person's poll after done = %s, want none", w.Body.String())
	}
	// done names the stored pair and its renewal bound, and says so again on a later poll.
	again, w2 := e.poll(t, e.member, got.SignInID)
	for _, d := range []awsSignInReply{st, again} {
		if d.State != awsSignInDone || d.AccountID != "111111111111" || d.RoleName != "AdministratorAccess" || d.AccountName != "" ||
			!equalTimePtr(d.RenewsUntil, awsSignInExpiresAt(blob.lastUsable())) {
			t.Fatalf("done = %+v (again: %s), want the stored pair renewable until %v", d, w2.Body.String(), blob.lastUsable())
		}
	}

	starts := e.audit.find("harness.login.start")
	if len(starts) != 1 || starts[0].Target != got.SignInID {
		t.Fatalf("login.start rows = %+v, want one on the sign-in id", starts)
	}
	if m := auditKeys(t, starts[0]); m["flow"] != "server" || m["egress"] != nil || m["model_provider"] != e.p.ID {
		t.Errorf("login.start data = %v, want flow server, no egress, the provider", m)
	}
	caps := e.audit.find("harness.credential.capture")
	if len(caps) != 1 {
		t.Fatalf("capture rows = %d, want 1", len(caps))
	}
	if m := auditKeys(t, caps[0]); m["source"] != "server" || m["sign_in_id"] != got.SignInID {
		t.Errorf("capture data = %v, want source server and the sign-in id", m)
	}
	e.assertNoLeak(t, rec.DeviceCode, rec.ClientSecret, blob.AccessToken, blob.RefreshToken)
}

// Another person's GET or choice with the member's id answers none; a second
// POST replaces the first sign-in.
func TestAWSServerSignIn_OwnAndLatestOnly(t *testing.T) {
	e := newServerSignIn(t, pinnedTo("111111111111", "AdministratorAccess"))
	first := e.start(t)
	other := ssoSession(t, "sub-other", "other@corp.example", oidc.RoleUser)
	if st, w := e.poll(t, other, first.SignInID); st.State != awsSignInNone {
		t.Fatalf("another person's GET = %s, want none", w.Body.String())
	}
	body, _ := json.Marshal(map[string]string{"sign_in_id": first.SignInID, "account_id": "111111111111", "role_name": "AdministratorAccess"})
	if w := doSSO(t, e.srv, http.MethodPost, e.path()+"/choice", other, string(body)); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"none"`) {
		t.Fatalf("another person's choice = %d %s, want none", w.Code, w.Body.String())
	}
	second := e.start(t)
	if st, w := e.poll(t, e.member, first.SignInID); st.State != awsSignInNone {
		t.Fatalf("the replaced sign-in = %s, want none", w.Body.String())
	}
	if st, w := e.poll(t, e.member, second.SignInID); st.State != awsSignInWaiting {
		t.Fatalf("the latest sign-in = %s, want waiting", w.Body.String())
	}
}

// slow_down adds five seconds to the interval; an AWS answer with no usable
// shape keeps the sign-in and answers 503 with Retry-After.
func TestAWSServerSignIn_SlowDown(t *testing.T) {
	e := newServerSignIn(t, pinnedTo("111111111111", "AdministratorAccess"))
	got := e.start(t)
	e.faults.add("SlowDownException")
	if st, w := e.poll(t, e.member, got.SignInID); st.State != awsSignInWaiting || st.IntervalSeconds != got.IntervalSeconds+5 {
		t.Fatalf("after slow_down = %s, want waiting at interval %d", w.Body.String(), got.IntervalSeconds+5)
	}
	e.faults.add("InternalServerException")
	if _, w := e.poll(t, e.member, got.SignInID); w.Code != http.StatusServiceUnavailable || w.Header().Get("Retry-After") == "" ||
		!strings.Contains(w.Body.String(), reasonAWSSignInUnreachable) {
		t.Fatalf("an AWS server fault = %d %s, want 503 %s with Retry-After", w.Code, w.Body.String(), reasonAWSSignInUnreachable)
	}
	if _, pending := e.held(); !pending {
		t.Fatal("a slowed sign-in lost its pending record")
	}
}

// Expiry and denial end the sign-in: the pending record deleted and one
// refuse row with the reason.
func TestAWSServerSignIn_Ends(t *testing.T) {
	for _, tc := range []struct {
		name, fault, state, reason string
		lapse                      bool
	}{
		{"the code lapsed", "", awsSignInExpired, reasonAWSSignInExpired, true},
		{"AWS says expired", "ExpiredTokenException", awsSignInExpired, reasonAWSSignInExpired, false},
		{"the person denied it", "AccessDeniedException", awsSignInDenied, reasonAWSSignInDenied, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newServerSignIn(t, pinnedTo("111111111111", "AdministratorAccess"))
			got := e.start(t)
			if tc.lapse {
				e.clk.step(time.Hour)
			} else {
				e.faults.add(tc.fault)
			}
			st, w := e.poll(t, e.member, got.SignInID)
			if st.State != tc.state || st.Reason != tc.reason {
				t.Fatalf("answer = %s, want %s %s", w.Body.String(), tc.state, tc.reason)
			}
			if session, pending := e.held(); session || pending {
				t.Fatalf("session %v, pending %v; want neither", session, pending)
			}
			refuses := e.audit.find("harness.credential.refuse")
			if len(refuses) != 1 || auditKeys(t, refuses[0])["reason"] != tc.reason || auditKeys(t, refuses[0])["sign_in_id"] != got.SignInID {
				t.Fatalf("refuse rows = %+v, want one with %s", refuses, tc.reason)
			}
		})
	}
}

// Two replicas redeem the same code: one stores, the other's invalid_grant
// reads the stored session as done. One capture row.
func TestAWSServerSignIn_TwoRedeemsDoneOnce(t *testing.T) {
	e := newServerSignIn(t, pinnedTo("111111111111", "AdministratorAccess"))
	got := e.start(t)
	replica := New(e.srv.cfg)
	if st, w := e.poll(t, e.member, got.SignInID); st.State != awsSignInWaiting {
		t.Fatalf("first replica = %s", w.Body.String())
	}
	other := &serverSignIn{srv: replica, p: e.p, clk: e.clk, audit: e.audit}
	if st, w := other.poll(t, e.member, got.SignInID); st.State != awsSignInWaiting {
		t.Fatalf("second replica = %s", w.Body.String())
	}
	e.fake.Approve()
	if st, w := e.poll(t, e.member, got.SignInID); st.State != awsSignInDone {
		t.Fatalf("first replica after approval = %s, want done", w.Body.String())
	}
	e.faults.add("InvalidGrantException")
	if st, w := other.poll(t, e.member, got.SignInID); st.State != awsSignInDone {
		t.Fatalf("second replica after the code was spent = %s, want done", w.Body.String())
	}
	if n := len(e.audit.find("harness.credential.capture")); n != 1 {
		t.Fatalf("capture rows = %d, want 1", n)
	}
}

// A session AWS does not list for the pin, and a provider edited mid-flow,
// store nothing.
func TestAWSServerSignIn_StoresNothingOnMismatch(t *testing.T) {
	t.Run("pin not listed", func(t *testing.T) {
		e := newServerSignIn(t, pinnedTo("123456789012", "BedrockUser"))
		got := e.start(t)
		e.fake.Approve()
		st, w := e.poll(t, e.member, got.SignInID)
		if st.State != awsSignInFailed || st.Reason != reasonCaptureAccountRolePin {
			t.Fatalf("answer = %s, want failed %s", w.Body.String(), reasonCaptureAccountRolePin)
		}
		if session, pending := e.held(); session || pending {
			t.Fatalf("session %v, pending %v; want neither", session, pending)
		}
	})
	t.Run("provider edited", func(t *testing.T) {
		e := newServerSignIn(t, pinnedTo("111111111111", "AdministratorAccess"))
		got := e.start(t)
		live := credentialSite(pinnedTo("111111111111", "AdministratorAccess"))
		live.ModelProviders.Providers[0].UID = e.p.UID
		live.ModelProviders.Providers[0].Bedrock.BaseURL = brBaseURL
		e.st.setSite(live)
		e.fake.Approve()
		st, w := e.poll(t, e.member, got.SignInID)
		if st.State != awsSignInFailed || st.Reason != reasonCaptureProviderChanged {
			t.Fatalf("answer = %s, want failed %s", w.Body.String(), reasonCaptureProviderChanged)
		}
		if session, _ := e.held(); session {
			t.Fatal("a sign-in for the old provider stored a session")
		}
	})
}

// Unpinned and reaching two accounts, the sign-in lists them; a choice not
// listed is refused, a listed one is stored.
func TestAWSServerSignIn_ChooseRoundTrip(t *testing.T) {
	e := newServerSignIn(t, pinnedTo("", ""))
	e.fake.SetAccounts([]awsssofake.Account{
		{AccountID: "111111111111", Roles: []string{"BedrockRunner"}},
		{AccountID: "222222222222", Roles: []string{"ReadOnly"}},
	})
	got := e.start(t)
	if w := e.choose(t, got.SignInID, "111111111111", "BedrockRunner"); w.Code != http.StatusConflict {
		t.Fatalf("a choice while waiting = %d %s, want 409", w.Code, w.Body.String())
	}
	e.fake.Approve()
	st, w := e.poll(t, e.member, got.SignInID)
	if st.State != awsSignInChoose || len(st.Accounts) != 2 {
		t.Fatalf("answer = %s, want choose with two accounts", w.Body.String())
	}
	rec := e.pendingRecord(t)
	if rec.AccessToken == "" {
		t.Fatal("a choosing sign-in keeps no session")
	}
	e.assertNoLeak(t, rec.DeviceCode, rec.ClientSecret, rec.AccessToken, rec.RefreshToken)
	if w := e.choose(t, got.SignInID, "111111111111", "ReadOnly"); w.Code != http.StatusUnprocessableEntity {
		t.Fatalf("an unlisted pair = %d %s, want 422", w.Code, w.Body.String())
	}
	if w := e.choose(t, got.SignInID, "222222222222", "ReadOnly"); w.Code != http.StatusNoContent {
		t.Fatalf("a listed pair = %d %s, want 204", w.Code, w.Body.String())
	}
	blob, found, err := e.srv.readAWSSSOBlob(context.Background(), chosenProvider{provider: e.p, owner: e.sessionOwner(t)}.awsScope())
	if err != nil || !found || blob.AccountID != "222222222222" || blob.RoleName != "ReadOnly" {
		t.Fatalf("stored blob = %+v, %v, %v; want the chosen pair", blob, found, err)
	}
}

// With the switch unset, the sign-in still answers a sandbox's run id.
func TestAWSServerSignIn_SandboxUnchanged(t *testing.T) {
	e := newServerSignIn(t, ssoProvider())
	e.srv.cfg.AWSSignInServer = false
	w := doSSO(t, e.srv, http.MethodPost, e.path(), e.member, "{}")
	if w.Code != http.StatusOK || strings.Contains(w.Body.String(), `"flow"`) {
		t.Fatalf("sandbox sign-in = %d %s, want today's answer", w.Code, w.Body.String())
	}
	signInRunID(t, w.Body.String())
}

// A held run is released when a server sign-in started after the hold
// stores: eagerly, and by the reconcile-on-read from the blob's own sign-in id.
func TestAWSServerSignIn_ReleasesHeldRun(t *testing.T) {
	t.Run("eagerly", func(t *testing.T) {
		f, p := providerReauthFixture(t)
		putProviderBlob(t, f, p, deadSSOBlob())
		if w := f.resolve(t); w.Code != http.StatusLocked {
			t.Fatalf("resolve on a lapsed session = %d, want 423", w.Code)
		}
		ap := onlyReauthRow(t, f.srv)
		tgt := loginTarget{scope: chosenProvider{provider: p, owner: "alice@example.com"}.awsScope(), provider: &p,
			startURL: p.Bedrock.SSOStartURL, region: p.Bedrock.Region,
			pin: awsSSOPin{AccountID: p.Bedrock.SSOAccountID, RoleName: p.Bedrock.SSORoleName}}
		var stamp loginRunStamp
		if err := json.Unmarshal(mustJSON(awsSignInStamp(tgt)), &stamp); err != nil {
			t.Fatal(err)
		}
		now := time.Now().UTC()
		rec := awsSignInPending{SignInID: uuid.NewString(), ClientID: "client", ClientSecret: "client-secret",
			RegistrationExpiresAt: now.Add(24 * time.Hour), AccessToken: "access", RefreshToken: "refresh",
			TokenExpiresAt: now.Add(time.Hour), StartedAt: now.Add(time.Minute), Stamp: stamp}
		ctx := context.Background()
		if err := f.srv.putAWSSignInPending(ctx, tgt.scope, rec); err != nil {
			t.Fatal(err)
		}
		if st := f.srv.storeAWSSignIn(ctx, tgt, rec, p.Bedrock.SSOAccountID, p.Bedrock.SSORoleName); st.state != awsSignInDone {
			t.Fatalf("store = %+v, want done", st)
		}
		if got, _ := f.srv.cfg.Approvals.Get(ctx, ap.ID); got.State != types.ApprovalApproved {
			t.Fatalf("the hold is %s, want APPROVED", got.State)
		}
	})
	t.Run("on read", func(t *testing.T) {
		f := newReauthFixture(t, nil)
		f.putBlob(t, "alice@example.com", deadSSOBlob())
		if w := f.resolve(t); w.Code != http.StatusLocked {
			t.Fatalf("first resolve = %d, want 423", w.Code)
		}
		ap := onlyReauthRow(t, f.srv)
		fresh := liveSSOBlob()
		fresh.SignInID, fresh.SignInStartedAt = "sign-in-1", time.Now().Add(time.Second).UTC()
		f.putBlob(t, "alice@example.com", fresh)
		w := do(t, f.srv, http.MethodGet, "/api/v1/internal/approvals/"+ap.ID.String(), f.token, "")
		var got types.ApprovalRequest
		_ = json.Unmarshal(w.Body.Bytes(), &got)
		if w.Code != http.StatusOK || got.State != types.ApprovalApproved {
			t.Fatalf("poll = %d %s, want APPROVED from the blob's sign-in", w.Code, got.State)
		}
		var found bool
		for _, ev := range f.audit.events() {
			if ev.Action == "credential.reauth.resolve" && strings.Contains(string(ev.Data), `"sign_in_id":"sign-in-1"`) {
				found = true
			}
		}
		if !found {
			t.Error("the resolve row does not name the sign-in")
		}
	})
}

// A replica whose redeem of the code AWS already spent finds the session the
// other replica kept while it reads the portal: waiting, then done once that
// replica stores. Both finish; one capture row.
func TestAWSServerSignIn_RedeemWhileOtherReadsPortal(t *testing.T) {
	e := newServerSignIn(t, pinnedTo("111111111111", "AdministratorAccess"))
	got := e.start(t)
	other := &serverSignIn{srv: New(e.srv.cfg), p: e.p, clk: e.clk, audit: e.audit}
	if st, w := other.poll(t, e.member, got.SignInID); st.State != awsSignInWaiting {
		t.Fatalf("second replica = %s", w.Body.String())
	}
	reached, release := make(chan struct{}), make(chan struct{})
	var releaseOnce sync.Once
	free := func() { releaseOnce.Do(func() { close(release) }) }
	defer free() // a failure below must not leave the first poll parked
	var once sync.Once
	e.onRoles(func() { once.Do(func() { close(reached); <-release }) })
	e.fake.Approve()
	first := make(chan string, 1)
	go func() {
		st, w := e.poll(t, e.member, got.SignInID)
		first <- st.State + " " + w.Body.String()
	}()
	<-reached
	e.faults.add("InvalidGrantException")
	if st, w := other.poll(t, e.member, got.SignInID); st.State != awsSignInWaiting {
		t.Fatalf("second replica while the first reads the portal = %s, want waiting", w.Body.String())
	}
	free()
	if ans := <-first; !strings.HasPrefix(ans, awsSignInDone+" ") {
		t.Fatalf("first replica = %s, want done", ans)
	}
	if st, w := other.poll(t, e.member, got.SignInID); st.State != awsSignInDone {
		t.Fatalf("second replica after the store = %s, want done", w.Body.String())
	}
	if n := len(e.audit.find("harness.credential.capture")); n != 1 {
		t.Fatalf("capture rows = %d, want 1", n)
	}
}

// A spent code with no session kept or stored waits one interval, since the
// poll that redeemed it may not have kept the session yet; spent again after
// that, the sign-in ends refused.
func TestAWSServerSignIn_InvalidGrantFails(t *testing.T) {
	e := newServerSignIn(t, pinnedTo("111111111111", "AdministratorAccess"))
	got := e.start(t)
	e.faults.add("InvalidGrantException")
	if st, w := e.poll(t, e.member, got.SignInID); st.State != awsSignInWaiting {
		t.Fatalf("first spent answer = %s, want waiting", w.Body.String())
	}
	if rec := e.pendingRecord(t); rec.SpentSeenAt.IsZero() {
		t.Fatal("the first spent answer did not mark the pending record")
	}
	if n := len(e.audit.find("harness.credential.refuse")); n != 0 {
		t.Fatalf("refuse rows after the first spent answer = %d, want 0", n)
	}
	e.faults.add("InvalidGrantException")
	st, w := e.poll(t, e.member, got.SignInID)
	if st.State != awsSignInFailed || st.Reason != reasonAWSSignInRefused {
		t.Fatalf("answer = %s, want failed %s", w.Body.String(), reasonAWSSignInRefused)
	}
	if session, pending := e.held(); session || pending {
		t.Fatalf("session %v, pending %v; want neither", session, pending)
	}
	if n := len(e.audit.find("harness.credential.refuse")); n != 1 {
		t.Fatalf("refuse rows = %d, want 1", n)
	}
}

// A list of accounts left unanswered for ten minutes expires, at a GET and at
// a choice, with one refuse row.
// The accounts one replica lists can be polled for and chosen from at the replica that started the sign-in, whose own
// copy still waits for the approval; the time to choose is the newer list's.
func TestAWSServerSignIn_ChooseOnAnotherReplica(t *testing.T) {
	listedElsewhere := func(t *testing.T) (e *serverSignIn, id string) {
		t.Helper()
		e = newServerSignIn(t, pinnedTo("", ""))
		e.fake.SetAccounts([]awsssofake.Account{
			{AccountID: "111111111111", Roles: []string{"BedrockRunner"}},
			{AccountID: "222222222222", Roles: []string{"ReadOnly"}},
		})
		id = e.start(t).SignInID
		if st, w := e.poll(t, e.member, id); st.State != awsSignInWaiting {
			t.Fatalf("the starting replica = %s, want waiting", w.Body.String())
		}
		e.fake.Approve()
		other := &serverSignIn{srv: New(e.srv.cfg), p: e.p, clk: e.clk, audit: e.audit}
		if st, w := other.poll(t, e.member, id); st.State != awsSignInChoose {
			t.Fatalf("the other replica = %s, want choose", w.Body.String())
		}
		return e, id
	}
	t.Run("a choice", func(t *testing.T) {
		e, id := listedElsewhere(t)
		if w := e.choose(t, id, "222222222222", "ReadOnly"); w.Code != http.StatusNoContent {
			t.Fatalf("a listed pair at the starting replica = %d %s, want 204", w.Code, w.Body.String())
		}
	})
	t.Run("a poll, then a choice", func(t *testing.T) {
		e, id := listedElsewhere(t)
		if st, w := e.poll(t, e.member, id); st.State != awsSignInChoose || len(st.Accounts) != 2 {
			t.Fatalf("the starting replica = %s, want choose with two accounts", w.Body.String())
		}
		if w := e.choose(t, id, "111111111111", "BedrockRunner"); w.Code != http.StatusNoContent {
			t.Fatalf("a listed pair = %d %s, want 204", w.Code, w.Body.String())
		}
	})
	t.Run("an older list held here", func(t *testing.T) {
		e, id := listedElsewhere(t)
		scope, old := chosenProvider{provider: e.p, owner: e.pendingOwner(t)}.awsScope(), e.pendingRecord(t)
		old.ChooseSince = old.ChooseSince.Add(-2 * awsSignInChooseTTL)
		e.srv.awsSignIns.put(scope, old)
		if w := e.choose(t, id, "222222222222", "ReadOnly"); w.Code != http.StatusNoContent {
			t.Fatalf("a choice inside the newer list's time = %d %s, want 204", w.Code, w.Body.String())
		}
	})
}

func TestAWSServerSignIn_ChooseExpires(t *testing.T) {
	choosing := func(t *testing.T) (*serverSignIn, string) {
		t.Helper()
		e := newServerSignIn(t, pinnedTo("", ""))
		e.fake.SetAccounts([]awsssofake.Account{
			{AccountID: "111111111111", Roles: []string{"BedrockRunner"}},
			{AccountID: "222222222222", Roles: []string{"ReadOnly"}},
		})
		got := e.start(t)
		e.fake.Approve()
		if st, w := e.poll(t, e.member, got.SignInID); st.State != awsSignInChoose {
			t.Fatalf("answer = %s, want choose", w.Body.String())
		}
		e.clk.step(awsSignInChooseTTL + time.Minute)
		return e, got.SignInID
	}
	t.Run("at a GET", func(t *testing.T) {
		e, id := choosing(t)
		if st, w := e.poll(t, e.member, id); st.State != awsSignInExpired || st.Reason != reasonAWSSignInExpired {
			t.Fatalf("answer = %s, want expired", w.Body.String())
		}
		if _, pending := e.held(); pending {
			t.Fatal("an expired choice kept its pending record")
		}
		if n := len(e.audit.find("harness.credential.refuse")); n != 1 {
			t.Fatalf("refuse rows = %d, want 1", n)
		}
	})
	t.Run("at a choice", func(t *testing.T) {
		e, id := choosing(t)
		if w := e.choose(t, id, "222222222222", "ReadOnly"); w.Code != http.StatusConflict {
			t.Fatalf("a late choice = %d %s, want 409", w.Code, w.Body.String())
		}
		if session, pending := e.held(); session || pending {
			t.Fatalf("session %v, pending %v; want neither", session, pending)
		}
		if n := len(e.audit.find("harness.credential.refuse")); n != 1 {
			t.Fatalf("refuse rows = %d, want 1", n)
		}
	})
}

// An admin in the Admin view starts, polls and finishes their own sign-in.
func TestAWSServerSignIn_FromAdminView(t *testing.T) {
	e := newServerSignIn(t, pinnedTo("111111111111", "AdministratorAccess"))
	e.member = memberModeSSOSession(t, "sub-admin-view-aws", "av-aws@corp.example", oidc.RoleAdmin, false)
	got := e.start(t)
	if st, w := e.poll(t, e.member, got.SignInID); st.State != awsSignInWaiting {
		t.Fatalf("GET from the Admin view = %d %s, want waiting", w.Code, w.Body.String())
	}
	e.fake.Approve()
	if st, w := e.poll(t, e.member, got.SignInID); st.State != awsSignInDone {
		t.Fatalf("GET from the Admin view after approval = %d %s, want done", w.Code, w.Body.String())
	}
}

// An AWS CLI component's server sign-in lands under the row's own name, with
// both capture rows; another person naming its id gets none.
func TestAWSServerSignIn_CLIComponent(t *testing.T) {
	e := &serverSignIn{door: "/api/v1/components/" + cliAWSID + "/sign-in"}
	var st *signInStore
	e.srv, st, e.audit, e.sec = signInFixture(t, nil, types.SiteConfig{})
	cst := &cliSignInStore{signInStore: st}
	if _, err := cst.CreateComponent(context.Background(), types.Component{ID: uuid.MustParse(cliAWSID), Name: "AWS", Definition: cliAWSRowDef()}); err != nil {
		t.Fatal(err)
	}
	e.srv.cfg.Store = cst
	e.wireAWS(t)
	a := cliAWSRow()
	e.fake.SetAccounts([]awsssofake.Account{{AccountID: a.AccountID, Roles: []string{a.RoleName}}})
	got := e.start(t)
	rec := func() awsSignInPending {
		memSecretsMu.Lock()
		defer memSecretsMu.Unlock()
		var r awsSignInPending
		for _, rows := range e.sec.owned {
			if raw, ok := rows[cliSecretName(cliAWSID, providerSSOPendingPart)]; ok {
				_ = json.Unmarshal(raw, &r)
			}
		}
		return r
	}()
	if rec.DeviceCode == "" {
		t.Fatal("no pending sign-in stored under the row's name")
	}
	other := ssoSession(t, "sub-other", "other@corp.example", oidc.RoleUser)
	if st, w := e.poll(t, other, got.SignInID); st.State != awsSignInNone {
		t.Fatalf("another person's GET = %d %s, want none", w.Code, w.Body.String())
	}
	e.fake.Approve()
	if st, w := e.poll(t, e.member, got.SignInID); st.State != awsSignInDone {
		t.Fatalf("answer = %d %s, want done", w.Code, w.Body.String())
	}
	memSecretsMu.Lock()
	var stored, pending bool
	for _, rows := range e.sec.owned {
		_, s := rows[cliSecretName(cliAWSID, providerSSOPart)]
		_, p := rows[cliSecretName(cliAWSID, providerSSOPendingPart)]
		stored, pending = stored || s, pending || p
	}
	memSecretsMu.Unlock()
	if !stored || pending {
		t.Fatalf("stored %v, pending %v; want the session and no pending record", stored, pending)
	}
	if c, cli := len(e.audit.find("harness.credential.capture")), len(e.audit.find("cli.signin.capture")); c != 1 || cli != 1 {
		t.Fatalf("capture rows = %d, cli.signin.capture rows = %d, want 1 each", c, cli)
	}
	e.assertNoLeak(t, rec.DeviceCode, rec.ClientSecret, e.fake.AccessToken())
}

// expiryRecorder records the expiry each Put carries (secretstore.WithExpiry).
type expiryRecorder struct {
	secretstore.Store
	mu *sync.Mutex
	at map[string][]time.Time
}

func (r expiryRecorder) Put(ctx context.Context, name string, v []byte) error {
	if at, ok := secretstore.ExpiryFrom(ctx); ok {
		r.mu.Lock()
		r.at[name] = append(r.at[name], at)
		r.mu.Unlock()
	}
	return r.Store.Put(ctx, name, v)
}

func (r expiryRecorder) For(owner string) secretstore.Store {
	return expiryRecorder{Store: r.Store.For(owner), mu: r.mu, at: r.at}
}

// The pending record is written with the expiry the store's sweep deletes it
// at: the device code's while waiting, 15 minutes once a session is kept, and
// the choice's ten while choosing.
func TestAWSServerSignIn_PendingExpiry(t *testing.T) {
	e := newServerSignIn(t, pinnedTo("", ""))
	rec := expiryRecorder{Store: e.sec, mu: &sync.Mutex{}, at: map[string][]time.Time{}}
	e.srv.cfg.Secrets = rec
	e.fake.SetAccounts([]awsssofake.Account{
		{AccountID: "111111111111", Roles: []string{"BedrockRunner"}},
		{AccountID: "222222222222", Roles: []string{"ReadOnly"}},
	})
	got := e.start(t)
	waiting := e.pendingRecord(t)
	e.fake.Approve()
	if st, w := e.poll(t, e.member, got.SignInID); st.State != awsSignInChoose {
		t.Fatalf("answer = %s, want choose", w.Body.String())
	}
	choosing := e.pendingRecord(t)
	want := []time.Time{waiting.ExpiresAt, choosing.ChooseSince.Add(awsSignInTokensTTL), choosing.ChooseSince.Add(awsSignInChooseTTL)}
	rec.mu.Lock()
	gotAt := rec.at[providerSecretName(e.p.UID, providerSSOPendingPart)]
	rec.mu.Unlock()
	if len(gotAt) != len(want) {
		t.Fatalf("pending writes carried expiries %v, want %v", gotAt, want)
	}
	for i := range want {
		if !gotAt[i].Equal(want[i]) {
			t.Errorf("write %d expires %v, want %v", i, gotAt[i], want[i])
		}
	}
}

// A session whose only account and role came from AWS's list answers done
// with the account's listed name.
func TestAWSServerSignIn_DoneNamesTheListedAccount(t *testing.T) {
	e := newServerSignIn(t, pinnedTo("", ""))
	e.fake.SetAccounts([]awsssofake.Account{{AccountID: "333333333333", Roles: []string{"BedrockRunner"}}})
	got := e.start(t)
	e.fake.Approve()
	st, w := e.poll(t, e.member, got.SignInID)
	if st.State != awsSignInDone || st.AccountID != "333333333333" || st.RoleName != "BedrockRunner" || st.AccountName != "fake-account-333333333333" {
		t.Fatalf("done = %s, want the listed account by name", w.Body.String())
	}
}

// AWS refusing the code ends the sign-in failed with AWS's error code, and
// nothing of AWS's message.
func TestAWSServerSignIn_FailedCarriesTheAWSCode(t *testing.T) {
	e := newServerSignIn(t, pinnedTo("111111111111", "AdministratorAccess"))
	got := e.start(t)
	e.faults.add("InvalidClientException")
	st, w := e.poll(t, e.member, got.SignInID)
	if st.State != awsSignInFailed || st.Reason != reasonAWSSignInRefused || st.AWSCode != "InvalidClientException" {
		t.Fatalf("answer = %s, want failed aws_refused with the code", w.Body.String())
	}
	if strings.Contains(w.Body.String(), "fault") {
		t.Fatalf("answer = %s carries AWS's message", w.Body.String())
	}
}

// AWS not answering is a 503 that names the host wardynd could not reach.
func TestAWSServerSignIn_UnreachableNamesTheHost(t *testing.T) {
	e := newServerSignIn(t, pinnedTo("111111111111", "AdministratorAccess"))
	got := e.start(t)
	e.faults.add("InternalServerException")
	_, w := e.poll(t, e.member, got.SignInID)
	var body errorBody
	u, err := url.Parse(e.srv.cfg.AWSSSOEndpointOverride)
	if err != nil || w.Code != http.StatusServiceUnavailable || json.Unmarshal(w.Body.Bytes(), &body) != nil ||
		body.Reason != reasonAWSSignInUnreachable || body.Host == "" || body.Host != u.Host {
		t.Fatalf("answer = %d %s, want 503 naming %s", w.Code, w.Body.String(), u.Host)
	}
	e.srv.cfg.AWSSSOEndpointOverride = ""
	for _, tc := range []struct{ op, want string }{
		{"create-token", "oidc.eu-west-1.amazonaws.com"},
		{"list-accounts", "portal.sso.eu-west-1.amazonaws.com"},
	} {
		if got := e.srv.awsSignInHost("eu-west-1", &awssso.Error{Kind: awssso.KindUnreachable, Op: tc.op}); got != tc.want {
			t.Errorf("host for %s = %q, want %q", tc.op, got, tc.want)
		}
	}
}

// A reply carries an AWS error code only in a code's shape: an exception
// name, "status NNN" or the client's "unusable response"; any phrase that
// could be AWS's message is dropped.
func TestAWSSignInCode_Shape(t *testing.T) {
	for code, want := range map[string]string{
		"InvalidClientException": "InvalidClientException",
		"status 403":             "status 403",
		"unusable response":      "unusable response",
		"Access denied for user": "",
		"status 4033":            "",
		"Invalid-Client":         "",
		"":                       "",
	} {
		if got := awsSignInCode(&awssso.Error{Kind: awssso.KindRefused, Op: "create-token", Code: code}); got != want {
			t.Errorf("awsSignInCode(%q) = %q, want %q", code, got, want)
		}
	}
}

// pendingOwner is the owner whose namespace holds the member's pending sign-in.
func (e *serverSignIn) pendingOwner(t *testing.T) string {
	t.Helper()
	memSecretsMu.Lock()
	defer memSecretsMu.Unlock()
	for owner, rows := range e.sec.owned {
		if _, ok := rows[providerSecretName(e.p.UID, providerSSOPendingPart)]; ok {
			return owner
		}
	}
	t.Fatal("no pending sign-in stored")
	return ""
}

// A sign-in a POST on another replica replaced answers none on the replica
// that still holds its copy, and AWS is not asked to redeem it.
func TestAWSServerSignIn_ReplacedOnAnotherReplica(t *testing.T) {
	e := newServerSignIn(t, pinnedTo("111111111111", "AdministratorAccess"))
	first := e.start(t)
	other := &serverSignIn{srv: New(e.srv.cfg), p: e.p, clk: e.clk, audit: e.audit, member: e.member}
	second := other.start(t)
	e.fake.Approve()
	e.faults.add("AuthorizationPendingException") // the next redeem's answer: left queued when none is made
	if st, w := e.poll(t, e.member, first.SignInID); st.State != awsSignInNone {
		t.Fatalf("the replaced sign-in on the replica holding its copy = %s, want none", w.Body.String())
	}
	e.faults.mu.Lock()
	left := len(e.faults.codes)
	e.faults.mu.Unlock()
	if left != 1 {
		t.Fatal("the replaced sign-in's device code was redeemed at AWS")
	}
	if session, pending := e.held(); session || !pending {
		t.Fatalf("session %v, pending %v; want no session and the latest sign-in still pending", session, pending)
	}
	if rec := e.pendingRecord(t); rec.SignInID != second.SignInID {
		t.Fatalf("pending sign-in = %s, want the latest %s", rec.SignInID, second.SignInID)
	}
}

// A replica with no copy of a sign-in whose store read fails answers the retryable 503, never none, which
// the console takes as final.
func TestAWSServerSignIn_StoreBlipOnAnotherReplica(t *testing.T) {
	e := newServerSignIn(t, pinnedTo("111111111111", "AdministratorAccess"))
	got := e.start(t)
	down := &atomic.Bool{}
	down.Store(true)
	cfg := e.srv.cfg
	cfg.Secrets = unavailableReads{Store: e.sec, down: down}
	other := &serverSignIn{srv: New(cfg), p: e.p, clk: e.clk, audit: e.audit, member: e.member}
	if _, w := other.poll(t, e.member, got.SignInID); w.Code != http.StatusServiceUnavailable ||
		!strings.Contains(w.Body.String(), `"reason":"`+reasonCaptureSignInBusy+`"`) {
		t.Fatalf("poll with the store down = %d %s, want 503 %s", w.Code, w.Body.String(), reasonCaptureSignInBusy)
	}
	down.Store(false)
	if st, w := other.poll(t, e.member, got.SignInID); st.State != awsSignInWaiting {
		t.Fatalf("poll once the store answers = %s, want waiting", w.Body.String())
	}
}

// Once WARDYN_AWS_SIGNIN is back on sandbox, a pending server sign-in's GET
// answers none and its choice 409; neither redeems nor stores, and the pending
// record is dropped.
func TestAWSServerSignIn_SandboxEndsPending(t *testing.T) {
	t.Run("at a GET", func(t *testing.T) {
		e := newServerSignIn(t, pinnedTo("111111111111", "AdministratorAccess"))
		got := e.start(t)
		e.fake.Approve()
		e.srv.cfg.AWSSignInServer = false
		if st, w := e.poll(t, e.member, got.SignInID); st.State != awsSignInNone {
			t.Fatalf("GET on sandbox = %s, want none", w.Body.String())
		}
		if session, pending := e.held(); session || pending {
			t.Fatalf("session %v, pending %v; want neither", session, pending)
		}
	})
	t.Run("at a choice", func(t *testing.T) {
		e := newServerSignIn(t, pinnedTo("", ""))
		e.fake.SetAccounts([]awsssofake.Account{
			{AccountID: "111111111111", Roles: []string{"BedrockRunner"}},
			{AccountID: "222222222222", Roles: []string{"ReadOnly"}},
		})
		got := e.start(t)
		e.fake.Approve()
		if st, w := e.poll(t, e.member, got.SignInID); st.State != awsSignInChoose {
			t.Fatalf("answer = %s, want choose", w.Body.String())
		}
		e.srv.cfg.AWSSignInServer = false
		if w := e.choose(t, got.SignInID, "222222222222", "ReadOnly"); w.Code != http.StatusConflict {
			t.Fatalf("choice on sandbox = %d %s, want 409", w.Code, w.Body.String())
		}
		if session, pending := e.held(); session || pending {
			t.Fatalf("session %v, pending %v; want neither", session, pending)
		}
	})
}

// A second choice racing the first, for another pair, finds the sign-in
// stored for the first's pair and answers 409; the same pair answers 204.
func TestAWSServerSignIn_SecondChoiceConflicts(t *testing.T) {
	e := newServerSignIn(t, pinnedTo("", ""))
	e.fake.SetAccounts([]awsssofake.Account{
		{AccountID: "111111111111", Roles: []string{"BedrockRunner"}},
		{AccountID: "222222222222", Roles: []string{"ReadOnly"}},
	})
	got := e.start(t)
	e.fake.Approve()
	if st, w := e.poll(t, e.member, got.SignInID); st.State != awsSignInChoose {
		t.Fatalf("answer = %s, want choose", w.Body.String())
	}
	rec, scope := e.pendingRecord(t), chosenProvider{provider: e.p, owner: e.pendingOwner(t)}.awsScope()
	if w := e.choose(t, got.SignInID, "111111111111", "BedrockRunner"); w.Code != http.StatusNoContent {
		t.Fatalf("first choice = %d %s, want 204", w.Code, w.Body.String())
	}
	// The racing request read the choosing record before the first stored.
	e.srv.awsSignIns.put(scope, rec)
	if w := e.choose(t, got.SignInID, "222222222222", "ReadOnly"); w.Code != http.StatusConflict {
		t.Fatalf("second choice for another pair = %d %s, want 409", w.Code, w.Body.String())
	}
	e.srv.awsSignIns.put(scope, rec)
	if w := e.choose(t, got.SignInID, "111111111111", "BedrockRunner"); w.Code != http.StatusNoContent {
		t.Fatalf("second choice for the stored pair = %d %s, want 204", w.Code, w.Body.String())
	}
	blob, found, err := e.srv.readAWSSSOBlob(context.Background(), scope)
	if err != nil || !found || blob.AccountID != "111111111111" || blob.RoleName != "BedrockRunner" {
		t.Fatalf("stored blob = %+v, %v, %v; want the first choice's pair", blob, found, err)
	}
}

// A person's server sign-in starts are bounded: past the burst a start answers
// 503 signin_busy and asks AWS nothing; another person, and the same person a
// little later, start as before.
func TestAWSServerSignIn_StartsBounded(t *testing.T) {
	e := newServerSignIn(t, pinnedTo("111111111111", "AdministratorAccess"))
	for range awsSignInStartBurst {
		e.start(t)
	}
	w := doSSO(t, e.srv, http.MethodPost, e.path(), e.member, "{}")
	if w.Code != http.StatusServiceUnavailable || !strings.Contains(w.Body.String(), `"reason":"`+reasonCaptureSignInBusy+`"`) ||
		w.Header().Get("Retry-After") != "12" || !strings.Contains(w.Body.String(), "too many AWS sign-ins") {
		t.Fatalf("start past the burst = %d %s (Retry-After %q), want 503 %s naming the start limit, Retry-After 12",
			w.Code, w.Body.String(), w.Header().Get("Retry-After"), reasonCaptureSignInBusy)
	}
	if n := len(e.audit.find("harness.login.start")); n != awsSignInStartBurst {
		t.Fatalf("login.start rows = %d, want %d", n, awsSignInStartBurst)
	}
	other := ssoSession(t, "sub-other", "other@corp.example", oidc.RoleUser)
	if w := doSSO(t, e.srv, http.MethodPost, e.path(), other, "{}"); w.Code != http.StatusOK {
		t.Fatalf("another person's start = %d %s, want 200", w.Code, w.Body.String())
	}
	e.clk.step(13 * time.Second)
	e.start(t)
}

// unavailableReads is a secret store whose reads fail as unreachable while down is set.
type unavailableReads struct {
	secretstore.Store
	down *atomic.Bool
}

func (u unavailableReads) List(ctx context.Context) ([]string, error) {
	if u.down.Load() {
		return nil, secretstore.ErrUnavailable
	}
	return u.Store.List(ctx)
}

func (u unavailableReads) Get(ctx context.Context, name string) ([]byte, error) {
	if u.down.Load() {
		return nil, secretstore.ErrUnavailable
	}
	return u.Store.Get(ctx, name)
}

func (u unavailableReads) For(owner string) secretstore.Store {
	return unavailableReads{Store: u.Store.For(owner), down: u.down}
}

// A secret store that does not answer the read before a redeem answers 503,
// which clients poll through, and asks AWS nothing; once it answers, the
// sign-in goes on.
func TestAWSServerSignIn_StoreBlipBeforeRedeem(t *testing.T) {
	e := newServerSignIn(t, pinnedTo("111111111111", "AdministratorAccess"))
	down := &atomic.Bool{}
	e.srv.cfg.Secrets = unavailableReads{Store: e.sec, down: down}
	got := e.start(t)
	e.fake.Approve()
	e.faults.add("AuthorizationPendingException") // the next redeem's answer: left queued when none is made
	down.Store(true)
	if _, w := e.poll(t, e.member, got.SignInID); w.Code != http.StatusServiceUnavailable || w.Header().Get("Retry-After") == "" ||
		!strings.Contains(w.Body.String(), `"reason":"`+reasonCaptureSignInBusy+`"`) {
		t.Fatalf("poll with the store down = %d %s, want 503 %s with Retry-After", w.Code, w.Body.String(), reasonCaptureSignInBusy)
	}
	e.faults.mu.Lock()
	left := len(e.faults.codes)
	e.faults.mu.Unlock()
	if left != 1 {
		t.Fatal("AWS was asked while the store did not answer")
	}
	down.Store(false)
	if st, w := e.poll(t, e.member, got.SignInID); st.State != awsSignInWaiting {
		t.Fatalf("poll once the store answers = %s, want waiting", w.Body.String())
	}
	if st, w := e.poll(t, e.member, got.SignInID); st.State != awsSignInDone {
		t.Fatalf("next poll = %s, want done", w.Body.String())
	}
}
