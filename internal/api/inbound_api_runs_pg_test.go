// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	jose "github.com/go-jose/go-jose/v4"
	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// apiRunsPeers is the PG store with a fixed list of database sessions, or a read error: the rig's own pool holds
// other connections of the server's login with no release label, which the peer guard rightly reads as too old.
type apiRunsPeers struct {
	PG       store.PG
	sessions []store.DBClientSession
	err      error
}

func (p apiRunsPeers) DBClientSessions(context.Context) ([]store.DBClientSession, error) {
	return p.sessions, p.err
}

// apiRunsEnv is the inbound rig with the switch on, a service identity, a policy to launch under, audit rows kept
// in the database and a peer set the guard accepts.
type apiRunsEnv struct {
	*inbEnv
	pol string
	n   int
}

func newAPIRunsEnv(t *testing.T) *apiRunsEnv {
	t.Helper()
	e := &apiRunsEnv{inbEnv: newInbEnv(t)}
	e.identity(t, svcName)
	e.pol = e.plainPolicy(t, "api-runs-pol")
	e.switchOn(t)
	e.h.srv.cfg.Store = overPG(apiRunsPeers{PG: e.st, sessions: []store.DBClientSession{peerSession("wardynd/0.12.0-rc.1/wardyn-0-aaaa1111")}})
	e.h.srv.cfg.Audit = pgTeeRecorder{rec: e.h.audit, pg: store.Recorder{Pool: e.pool}}
	return e
}

// apiRunsTrust adds an api_runs trust the only way it can be: held, then approved by a second person.
func (e *apiRunsEnv) apiRunsTrust(t *testing.T, name, sub, extra string) types.InboundTrust {
	t.Helper()
	t.Setenv(envGovernanceSecondHuman, "true")
	defer t.Setenv(envGovernanceSecondHuman, "")
	ch := inboundHeldChange(t, e.createTrust(t, e.sec, trustBody(name, svcName, sub, `,"scope":"api_runs"`+extra)))
	if w := e.decide(t, e.sec2, ch.ID); w.Code != http.StatusOK {
		t.Fatalf("approve the %s trust: %d %s", name, w.Code, w.Body.String())
	}
	trusts, err := e.st.ListInboundTrusts(context.Background(), svcName)
	if err != nil {
		t.Fatal(err)
	}
	for _, tr := range trusts {
		if tr.Name == name {
			return tr
		}
	}
	t.Fatalf("trust %s not stored", name)
	return types.InboundTrust{}
}

// providerToken is a provider token for sub whose claims carry a fresh jti, so no two share a replay key.
func (e *apiRunsEnv) providerToken(t *testing.T, sub string) string {
	t.Helper()
	workloadToken(t, inboundTestIssuer, inboundTestOrigin, sub) // sets workloadTestKey
	signer, err := jose.NewSigner(jose.SigningKey{Algorithm: jose.RS256, Key: workloadTestKey}, (&jose.SignerOptions{}).WithType("JWT"))
	if err != nil {
		t.Fatal(err)
	}
	e.n++
	payload, _ := json.Marshal(map[string]any{"iss": inboundTestIssuer, "aud": inboundTestOrigin, "sub": sub,
		"iat": time.Now().Unix(), "exp": time.Now().Add(5 * time.Minute).Unix(), "jti": fmt.Sprintf("%s-%d-%s", t.Name(), e.n, uuid.NewString())})
	sig, err := signer.Sign(payload)
	if err != nil {
		t.Fatal(err)
	}
	out, err := sig.CompactSerialize()
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// exchangeToken presents tok as the body's subject token; the body is built by the JSON encoder, so a test may put
// a control character in it.
func (e *apiRunsEnv) exchangeToken(t *testing.T, tok, extra string) *httptest.ResponseRecorder {
	t.Helper()
	b, _ := json.Marshal(tok)
	return exchangeFrom(t, e.h.srv, e.nextPeer(), `{"subject_token":`+string(b)+extra+`}`)
}

// mintAPIRuns exchanges a fresh provider token for sub and returns the answer.
func (e *apiRunsEnv) mintAPIRuns(t *testing.T, sub string) inboundExchangeResponse {
	t.Helper()
	w := e.exchangeToken(t, e.providerToken(t, sub), "")
	if w.Code != http.StatusCreated {
		t.Fatalf("exchange for %s: %d %s", sub, w.Code, w.Body.String())
	}
	var out inboundExchangeResponse
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	return out
}

func (e *apiRunsEnv) runBody() string {
	return `{"agent":"claude-code","task":"t","policy_id":"` + e.pol + `"}`
}

// createRun has bearer create a run and returns its id.
func (e *apiRunsEnv) createRun(t *testing.T, bearer string) uuid.UUID {
	t.Helper()
	w := do(t, e.h.srv, http.MethodPost, "/api/v1/runs", bearer, e.runBody())
	var created createRunResponse
	if w.Code != http.StatusCreated || json.Unmarshal(w.Body.Bytes(), &created) != nil {
		t.Fatalf("run create: %d %s, want 201", w.Code, w.Body.String())
	}
	waitForRecAudit(t, e.h.audit, created.ID, "run.create", "success")
	return created.ID
}

func (e *apiRunsEnv) tokenKinds(t *testing.T) (n int) {
	t.Helper()
	if err := e.pool.QueryRow(context.Background(), `SELECT count(*) FROM api_tokens WHERE principal = $1 AND kind = 'api_runs'`,
		svcPrin).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestPG_InboundTrustAPIRunsNeedsSecondHuman(t *testing.T) {
	e := newAPIRunsEnv(t)
	body := trustBody("ci-runs", svcName, "repo:org/ci", `,"scope":"api_runs"`)
	if w := e.createTrust(t, e.sec, body); w.Code != http.StatusConflict || respReason(w) != reasonInboundTrustScopeNeedsSecondHuman {
		t.Errorf("switch off: %d %s, want 409 %s", w.Code, w.Body.String(), reasonInboundTrustScopeNeedsSecondHuman)
	}
	if w := e.createTrust(t, e.sec, trustBody("bad", svcName, "repo:org/bad", `,"scope":"everything"`)); w.Code != http.StatusBadRequest ||
		respReason(w) != reasonInboundTrustInvalid || !strings.Contains(w.Body.String(), "scope") {
		t.Errorf("unknown scope: %d %s, want 400 %s naming scope", w.Code, w.Body.String(), reasonInboundTrustInvalid)
	}
	t.Setenv(envGovernanceSecondHuman, "true")
	// The admin token is a bypass of the second person, and a trust create refuses it before the scope is looked at.
	if w := do(t, e.h.srv, http.MethodPost, "/api/v1/inbound-trusts", adminToken, body); w.Code != http.StatusForbidden || respReason(w) != reasonInboundFederationNeedsPerson {
		t.Errorf("admin token: %d %s, want 403 %s", w.Code, w.Body.String(), reasonInboundFederationNeedsPerson)
	}
	if e.trustCount(t) != 0 {
		t.Fatal("a refused create wrote a trust")
	}
	ch := inboundHeldChange(t, e.createTrust(t, e.sec, body))
	if e.trustCount(t) != 0 {
		t.Fatal("a held create wrote a trust")
	}
	if w := e.decide(t, e.sec2, ch.ID); w.Code != http.StatusOK {
		t.Fatalf("approve: %d %s", w.Code, w.Body.String())
	}
	trusts, err := e.st.ListInboundTrusts(context.Background(), svcName)
	if err != nil || len(trusts) != 1 || trusts[0].Scope != types.InboundTrustScopeAPIRuns {
		t.Fatalf("trusts %+v (%v), want one with scope api_runs", trusts, err)
	}
	rows := e.auditRows("inbound_trust.create")
	if len(rows) != 1 || inboundRowData(t, rows[0])["scope"] != types.InboundTrustScopeAPIRuns {
		t.Errorf("inbound_trust.create rows %+v, want one naming scope api_runs", rows)
	}
}

func TestPG_InboundExchangeAPIRunsSingleUse(t *testing.T) {
	e := newAPIRunsEnv(t)
	tr := e.apiRunsTrust(t, "ci-runs", "repo:org/ci", "")
	plain := e.mustTrust(t, "gh-deploy", svcName, "repo:org/app", "")
	tok := e.providerToken(t, "repo:org/ci")
	w := e.exchangeToken(t, tok, "")
	if w.Code != http.StatusCreated || e.tokenKinds(t) != 1 {
		t.Fatalf("first exchange: %d %s (api_runs tokens %d), want 201 and one api_runs token", w.Code, w.Body.String(), e.tokenKinds(t))
	}
	if d := inboundRowData(t, e.exchangeRows("success")[0]); d["scope"] != types.InboundTrustScopeAPIRuns {
		t.Errorf("success row %v, want scope api_runs", d)
	}
	e.refillAuthFailed()
	if w := e.exchangeToken(t, tok, ""); w.Code != http.StatusUnauthorized || respReason(w) != reasonInboundSubjectTokenInvalid {
		t.Fatalf("second exchange of the same token: %d %s, want 401 %s", w.Code, w.Body.String(), reasonInboundSubjectTokenInvalid)
	}
	e.onlyDenied(t, 0, "replayed", &tr)
	if e.tokenKinds(t) != 1 {
		t.Errorf("api_runs tokens = %d after a replay, want 1", e.tokenKinds(t))
	}
	// An inbound trust's token is still reusable.
	for i := range 2 {
		if w := e.exchange(t, inboundTestOrigin, "repo:org/app", ""); w.Code != http.StatusCreated {
			t.Errorf("inbound exchange %d: %d %s, want 201", i+1, w.Code, w.Body.String())
		}
	}
	if n := e.exchangedCount(t, svcName); n != 2 {
		t.Errorf("inbound tokens = %d under %s, want 2", n, plain.Name)
	}
}

func TestPG_InboundExchangeAPIRunsFailedMintDoesNotSpendToken(t *testing.T) {
	e := newAPIRunsEnv(t)
	e.apiRunsTrust(t, "ci-runs", "repo:org/ci", `,"max_live":1`)
	e.mintAPIRuns(t, "repo:org/ci")
	tok := e.providerToken(t, "repo:org/ci")
	if w := e.exchangeToken(t, tok, ""); w.Code != http.StatusUnprocessableEntity || respReason(w) != reasonAPITokenCapReached {
		t.Fatalf("exchange at the cap: %d %s, want 422 %s", w.Code, w.Body.String(), reasonAPITokenCapReached)
	}
	if _, err := e.pool.Exec(context.Background(), `UPDATE api_tokens SET revoked_at = now() WHERE principal = $1`, svcPrin); err != nil {
		t.Fatal(err)
	}
	if w := e.exchangeToken(t, tok, ""); w.Code != http.StatusCreated {
		t.Errorf("the refused token once the cap cleared: %d %s, want 201 (a failed mint does not spend it)", w.Code, w.Body.String())
	}
}

func TestPG_InboundExchangeAPIRunsReencodedReplayRefused(t *testing.T) {
	e := newAPIRunsEnv(t)
	tr := e.apiRunsTrust(t, "ci-runs", "repo:org/ci", "")
	tok := e.providerToken(t, "repo:org/ci")
	parts := strings.Split(tok, ".")
	sig := parts[2]
	flipped := strings.Join([]string{parts[0], parts[1], sig[:len(sig)-1] + flipLow(sig[len(sig)-1])}, ".")
	broken := tok[:len(tok)/2] + "\n" + tok[len(tok)/2:]
	for i, variant := range []struct{ name, tok string }{{"a line break inside", broken}, {"the signature's pad bits flipped", flipped}} {
		e.refillAuthFailed()
		if w := e.exchangeToken(t, variant.tok, ""); w.Code != http.StatusUnauthorized || respReason(w) != reasonInboundSubjectTokenInvalid {
			t.Fatalf("%s: %d %s, want 401 %s", variant.name, w.Code, w.Body.String(), reasonInboundSubjectTokenInvalid)
		}
		e.onlyDenied(t, i, "subject_token_noncanonical", &tr)
	}
	if e.tokenKinds(t) != 0 {
		t.Fatalf("api_runs tokens = %d after refused spellings, want 0", e.tokenKinds(t))
	}
	if w := e.exchangeToken(t, tok, ""); w.Code != http.StatusCreated {
		t.Fatalf("the canonical spelling: %d %s, want 201 (a refused spelling spends nothing)", w.Code, w.Body.String())
	}
	e.refillAuthFailed()
	if w := e.exchangeToken(t, broken, ""); w.Code != http.StatusUnauthorized || e.tokenKinds(t) != 1 {
		t.Errorf("the line-break spelling after the canonical: %d, api_runs tokens %d, want 401 and 1", w.Code, e.tokenKinds(t))
	}
}

func TestPG_InboundExchangeAPIRunsLifetimeCapped(t *testing.T) {
	e := newAPIRunsEnv(t)
	e.apiRunsTrust(t, "ci-runs", "repo:org/ci", `,"token_ttl_seconds":3600`)
	e.mustTrust(t, "gh-deploy", svcName, "repo:org/app", `,"token_ttl_seconds":3600`)
	expect := func(what string, out inboundExchangeResponse, before time.Time, want time.Duration) {
		t.Helper()
		if w := before.Add(want); out.ExpiresAt.Before(w.Add(-5*time.Second)) || out.ExpiresAt.After(w.Add(5*time.Second)) {
			t.Errorf("%s: expires_at %v, want about %v", what, out.ExpiresAt, w)
		}
	}
	before := time.Now()
	expect("api_runs trust of 3600 s", e.mintAPIRuns(t, "repo:org/ci"), before, 900*time.Second)
	before = time.Now()
	w := e.exchangeToken(t, e.providerToken(t, "repo:org/ci"), `,"ttl_seconds":2000`)
	var out inboundExchangeResponse
	if w.Code != http.StatusCreated || json.Unmarshal(w.Body.Bytes(), &out) != nil {
		t.Fatalf("exchange asking 2000 s: %d %s", w.Code, w.Body.String())
	}
	expect("api_runs trust asked 2000 s", out, before, 900*time.Second)
	rows := e.exchangeRows("success")
	if d := inboundRowData(t, rows[len(rows)-1]); d["ttl_clamped_from_seconds"] != float64(2000) {
		t.Errorf("clamped row %v, want ttl_clamped_from_seconds 2000", d)
	}
	before = time.Now()
	expect("inbound trust of 3600 s", e.mustExchange(t, "repo:org/app", ""), before, time.Hour)
}

func TestPG_APIRunsTokenRouteSubset(t *testing.T) {
	e := newAPIRunsEnv(t)
	e.apiRunsTrust(t, "ci-runs", "repo:org/ci", "")
	tok := e.mintAPIRuns(t, "repo:org/ci").Token
	// A real run another trust created: a run route the token reaches answers it as the run's access check does.
	e.apiRunsTrust(t, "ci-other", "repo:org/other", "")
	id := e.createRun(t, e.mintAPIRuns(t, "repo:org/other").Token).String()
	for _, c := range []struct{ method, path string }{
		{http.MethodPost, "/api/v1/runs"}, {http.MethodPost, "/api/v1/runs/preflight"}, {http.MethodPost, "/api/v1/run-inputs"},
		{http.MethodGet, "/api/v1/audit"}, {http.MethodGet, "/api/v1/me"},
	} {
		if w := do(t, e.h.srv, c.method, c.path, tok, ""); w.Code == http.StatusForbidden && respReason(w) == "service_scope" {
			t.Errorf("%s %s: %d %s, want it reachable", c.method, c.path, w.Code, w.Body.String())
		}
	}
	for _, suffix := range []string{"", "/events", "/output", "/output/stream"} {
		if w := do(t, e.h.srv, http.MethodGet, "/api/v1/runs/"+id+suffix, tok, ""); w.Code != http.StatusNotFound || respReason(w) != reasonRunNotFound {
			t.Errorf("GET another trust's run %q: %d %s, want 404 %s", suffix, w.Code, w.Body.String(), reasonRunNotFound)
		}
	}
	for _, c := range []struct{ method, path string }{
		{http.MethodPost, "/api/v1/runs/" + id + "/kill"}, {http.MethodPatch, "/api/v1/runs/" + id},
		{http.MethodGet, "/api/v1/runs"}, {http.MethodGet, "/api/v1/workloads"}, {http.MethodGet, "/api/v1/presets"},
		{http.MethodDelete, "/api/v1/run-inputs/" + id},
	} {
		if w := do(t, e.h.srv, c.method, c.path, tok, ""); w.Code != http.StatusForbidden || respReason(w) != "service_scope" {
			t.Errorf("%s %s: %d %s, want 403 service_scope", c.method, c.path, w.Code, w.Body.String())
		}
	}
}

func TestPG_APIRunsTokenReadsOwnTrustRunsOnly(t *testing.T) {
	e := newAPIRunsEnv(t)
	e.apiRunsTrust(t, "ci-a", "repo:org/a", "")
	e.apiRunsTrust(t, "ci-b", "repo:org/b", "")
	tokA, tokB := e.mintAPIRuns(t, "repo:org/a").Token, e.mintAPIRuns(t, "repo:org/b").Token
	plain := e.mustMint(t, e.sponsor, svcName).Token
	own, other, viaPlain := e.createRun(t, tokA), e.createRun(t, tokB), e.createRun(t, plain)
	run, err := e.st.GetRun(context.Background(), own)
	if err != nil || run.CreatedViaTrust == nil {
		t.Fatalf("run %s: trust %v (%v), want one recorded", own, run.CreatedViaTrust, err)
	}
	if plainRun, err := e.st.GetRun(context.Background(), viaPlain); err != nil || plainRun.CreatedViaTrust != nil {
		t.Errorf("a plain service token's run records trust %v (%v), want none", plainRun.CreatedViaTrust, err)
	}
	// The own run wrote a line and completed, its capture finished, so both of its streams end. The rig dispatches no
	// sandbox, so the row also takes the data_out rule a dispatch would have stored.
	const ownOutput = "output of the trust run\n"
	writeExecOutput(t, e.h.srv.openExecOutput(types.AgentRun{ID: own}, false), ownOutput)
	if _, err := e.pool.Exec(context.Background(), `UPDATE agent_runs SET state = 'COMPLETED', ended_at = now(), data_out = 'allowed' WHERE id = $1`, own); err != nil {
		t.Fatal(err)
	}
	e.h.srv.finishRunOutput(context.Background(), own)
	ts := httptest.NewServer(panicFails(t, e.h.srv.Handler()))
	defer ts.Close()
	// stream reads one of the own run's stream routes until it ends, bounded by a deadline.
	stream := func(suffix string) []outFrame {
		t.Helper()
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, ts.URL+"/api/v1/runs/"+own.String()+suffix, nil)
		if err != nil {
			t.Fatal(err)
		}
		streamBearer(tokA)(req)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("GET own run %q: %v", suffix, err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("GET own run %q: %d, want 200", suffix, resp.StatusCode)
		}
		return (&outputStreamConn{t: t, resp: resp, sc: bufio.NewScanner(resp.Body)}).drain()
	}
	if frames := stream("/events"); !slices.ContainsFunc(frames, func(f outFrame) bool {
		return f.event == "ended" && strings.Contains(f.data, string(types.RunCompleted))
	}) {
		t.Errorf("own run events = %+v, want an ended event for COMPLETED", frames)
	}
	frames := stream("/output/stream")
	if !slices.ContainsFunc(frames, func(f outFrame) bool { return f.event == "output" && f.line(t).Text == ownOutput }) ||
		!slices.ContainsFunc(frames, func(f outFrame) bool { return f.event == "end" && f.end(t).State == types.RunCompleted }) {
		t.Errorf("own run output stream = %+v, want the run's line and its end", frames)
	}
	for _, suffix := range []string{"", "/events", "/output", "/output/stream"} {
		// The run itself and its output answer at once, 200 with what each serves; the streams were read above.
		if want := map[string]string{"": own.String(), "/output": strings.TrimSuffix(ownOutput, "\n")}[suffix]; want != "" {
			if w := do(t, e.h.srv, http.MethodGet, "/api/v1/runs/"+own.String()+suffix, tokA, ""); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), want) {
				t.Errorf("own run %q: %d %s, want 200 with %q", suffix, w.Code, w.Body.String(), want)
			}
		}
		for what, id := range map[string]uuid.UUID{"another trust's run": other, "a plain token's run": viaPlain} {
			if w := do(t, e.h.srv, http.MethodGet, "/api/v1/runs/"+id.String()+suffix, tokA, ""); w.Code != http.StatusNotFound {
				t.Errorf("%s %q: %d %s, want 404", what, suffix, w.Code, w.Body.String())
			}
		}
	}
	audit := func(id uuid.UUID) []types.AuditEvent {
		w := do(t, e.h.srv, http.MethodGet, "/api/v1/audit?run_id="+id.String(), tokA, "")
		var rows []types.AuditEvent
		if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &rows) != nil {
			t.Fatalf("GET /audit?run_id=%s: %d %s, want 200", id, w.Code, w.Body.String())
		}
		return rows
	}
	if len(audit(own)) == 0 {
		t.Error("the token's own run has no audit rows")
	}
	for what, id := range map[string]uuid.UUID{"another trust's run": other, "a plain token's run": viaPlain} {
		if rows := audit(id); len(rows) != 0 {
			t.Errorf("%s: %d audit rows, want the empty 200", what, len(rows))
		}
	}
	// The service's plain token still reads every run of the service.
	if w := do(t, e.h.srv, http.MethodGet, "/api/v1/runs/"+other.String(), plain, ""); w.Code != http.StatusOK {
		t.Errorf("plain token reading an api_runs run: %d %s, want 200", w.Code, w.Body.String())
	}
}

func TestPG_APIRunsIdempotencyKeyCannotReplayAnotherTrustsRun(t *testing.T) {
	e := newAPIRunsEnv(t)
	e.apiRunsTrust(t, "ci-a", "repo:org/a", "")
	e.apiRunsTrust(t, "ci-b", "repo:org/b", "")
	tokA, tokB := e.mintAPIRuns(t, "repo:org/a").Token, e.mintAPIRuns(t, "repo:org/b").Token
	plain := e.mustMint(t, e.sponsor, svcName).Token
	post := func(tok, key string) (*httptest.ResponseRecorder, createRunResponse) {
		w := keyedPost(t, e.h.srv, http.MethodPost, "/api/v1/runs", e.runBody(), bearerAuth(tok), map[string]string{"Idempotency-Key": key})
		var created createRunResponse
		_ = json.Unmarshal(w.Body.Bytes(), &created)
		return w, created
	}
	for what, other := range map[string]string{"another trust's token": tokB, "a plain service token": plain} {
		key := "key-" + uuid.NewString()
		w, first := post(other, key)
		if w.Code != http.StatusCreated {
			t.Fatalf("%s creates under the key: %d %s", what, w.Code, w.Body.String())
		}
		w, mine := post(tokA, key)
		if w.Code != http.StatusCreated || w.Header().Get(idempotentReplayedHeader) != "" || mine.ID == first.ID {
			t.Errorf("api_runs token under %s's key: %d %s replayed=%q, want a fresh run, never run %s", what, w.Code, w.Body.String(),
				w.Header().Get(idempotentReplayedHeader), first.ID)
		}
		// Force the api_runs token's claim to name the other run: the replay answers as a key held to another request.
		if _, err := e.pool.Exec(context.Background(), `UPDATE run_create_keys SET run_id = $1 WHERE run_id = $2`, first.ID, mine.ID); err != nil {
			t.Fatal(err)
		}
		if w, _ := post(tokA, key); w.Code != http.StatusUnprocessableEntity || respReason(w) != reasonIdempotencyKeyReused {
			t.Errorf("forced claim naming %s's run: %d %s, want 422 %s", what, w.Code, w.Body.String(), reasonIdempotencyKeyReused)
		}
	}
	key := "key-" + uuid.NewString()
	_, first := post(tokA, key)
	if w, again := post(tokA, key); w.Code != http.StatusCreated || again.ID != first.ID || w.Header().Get(idempotentReplayedHeader) != "true" {
		t.Errorf("the same token replaying its own key: %d %s, want the first run %s replayed", w.Code, w.Body.String(), first.ID)
	}
}

func TestPG_APIRunsRunRecordsTrust(t *testing.T) {
	e := newAPIRunsEnv(t)
	tr := e.apiRunsTrust(t, "ci-runs", "repo:org/ci", "")
	id := e.createRun(t, e.mintAPIRuns(t, "repo:org/ci").Token)
	run, err := e.st.GetRun(context.Background(), id)
	if err != nil || run.CreatedViaTrust == nil || *run.CreatedViaTrust != tr.ID {
		t.Fatalf("run trust %v (%v), want %s", run.CreatedViaTrust, err, tr.ID)
	}
	ev := waitForRecAudit(t, e.h.audit, id, "run.create", "success")
	var data map[string]any
	if err := json.Unmarshal(ev.Data, &data); err != nil || data["inbound_trust"] != tr.ID.String() {
		t.Errorf("run.create data %v (%v), want inbound_trust %s", data, err, tr.ID)
	}
	if w := do(t, e.h.srv, http.MethodGet, "/api/v1/runs/"+id.String(), e.mintAPIRuns(t, "repo:org/ci").Token, ""); strings.Contains(w.Body.String(), "created_via_trust") {
		t.Errorf("the run's wire form names created_via_trust: %s", w.Body.String())
	}
}

func TestPG_APIRunsPeerGuard(t *testing.T) {
	e := newAPIRunsEnv(t)
	e.apiRunsTrust(t, "ci-runs", "repo:org/ci", "")
	e.mustTrust(t, "gh-deploy", svcName, "repo:org/app", "")
	stale := []store.DBClientSession{peerSession("wardynd/0.12.0-rc.1/wardyn-0-aaaa1111"), peerSession("wardynd/0.11.2/wardyn-1-bbbb2222")}
	for _, c := range []struct {
		name     string
		peers    apiRunsPeers
		reason   string
		retryHdr string
	}{
		{"a stale peer", apiRunsPeers{PG: e.st, sessions: stale}, reasonInboundAPIRunsPeerTooOld, "60"},
		{"unreadable sessions", apiRunsPeers{PG: e.st, err: fmt.Errorf("no access")}, reasonInboundAPIRunsPeersUnreadable, ""},
	} {
		e.h.srv.cfg.Store = overPG(c.peers)
		w := e.exchangeToken(t, e.providerToken(t, "repo:org/ci"), "")
		if w.Code != http.StatusServiceUnavailable || respReason(w) != c.reason || w.Header().Get("Retry-After") != c.retryHdr {
			t.Errorf("%s at the exchange: %d %s Retry-After %q, want 503 %s %q", c.name, w.Code, w.Body.String(), w.Header().Get("Retry-After"), c.reason, c.retryHdr)
		}
		if strings.Contains(w.Body.String(), "0.11.2") || strings.Contains(w.Body.String(), "wardyn-1-bbbb2222") {
			t.Errorf("%s: the refusal names a replica: %s", c.name, w.Body.String())
		}
		t.Setenv(envGovernanceSecondHuman, "true")
		w = e.createTrust(t, e.sec, trustBody("ci-more", svcName, "repo:org/more", `,"scope":"api_runs"`))
		t.Setenv(envGovernanceSecondHuman, "")
		if w.Code != http.StatusServiceUnavailable || respReason(w) != c.reason {
			t.Errorf("%s at an api_runs trust create: %d %s, want 503 %s", c.name, w.Code, w.Body.String(), c.reason)
		}
		// An inbound trust's exchange and create ignore the peers.
		if w := e.exchange(t, inboundTestOrigin, "repo:org/app", ""); w.Code != http.StatusCreated {
			t.Errorf("%s at an inbound exchange: %d %s, want 201", c.name, w.Code, w.Body.String())
		}
	}
	if e.tokenKinds(t) != 0 || e.trustCount(t) != 2 {
		t.Errorf("api_runs tokens %d, trusts %d after the refusals, want 0 and 2", e.tokenKinds(t), e.trustCount(t))
	}
}

func TestPG_APIRunsApprovalRefusedByStalePeer(t *testing.T) {
	e := newAPIRunsEnv(t)
	t.Setenv(envGovernanceSecondHuman, "true")
	ch := inboundHeldChange(t, e.createTrust(t, e.sec, trustBody("ci-runs", svcName, "repo:org/ci", `,"scope":"api_runs"`)))
	current := e.h.srv.cfg.Store
	e.h.srv.cfg.Store = overPG(apiRunsPeers{PG: e.st, sessions: []store.DBClientSession{peerSession("wardynd/0.11.2/wardyn-1-bbbb2222")}})
	if w := e.decide(t, e.sec2, ch.ID); w.Code != http.StatusServiceUnavailable || respReason(w) != reasonInboundAPIRunsPeerTooOld {
		t.Errorf("approve with a stale peer: %d %s, want 503 %s", w.Code, w.Body.String(), reasonInboundAPIRunsPeerTooOld)
	}
	if e.trustCount(t) != 0 {
		t.Fatal("a refused approval wrote a trust")
	}
	e.h.srv.cfg.Store = current
	if w := e.decide(t, e.sec2, ch.ID); w.Code != http.StatusOK {
		t.Fatalf("approve once the peer is gone: %d %s", w.Code, w.Body.String())
	}
	if e.trustCount(t) != 1 {
		t.Errorf("%d trusts after the approval, want 1", e.trustCount(t))
	}
}

func TestPG_InboundHeldCreatePayloadHasNoScope(t *testing.T) {
	e := newAPIRunsEnv(t)
	t.Setenv(envGovernanceSecondHuman, "true")
	ch := inboundHeldChange(t, e.createTrust(t, e.sec, trustBody("gh-deploy", svcName, "repo:org/app", "")))
	payloadOf := func(id uuid.UUID) map[string]any {
		stored, err := e.st.GetGovernanceChange(context.Background(), id)
		var payload map[string]any
		if err != nil || json.Unmarshal(stored.Payload, &payload) != nil {
			t.Fatalf("read the held change's payload: %v", err)
		}
		return payload
	}
	payload := payloadOf(ch.ID)
	if _, has := payload["scope"]; has {
		t.Errorf("an inbound held create's payload names a scope: %v; an older replica's strict decode would refuse it", payload)
	}
	held := inboundHeldChange(t, e.createTrust(t, e.sec, trustBody("ci-runs", svcName, "repo:org/ci", `,"scope":"api_runs"`)))
	if payload = payloadOf(held.ID); payload["scope"] != types.InboundTrustScopeAPIRuns {
		t.Errorf("an api_runs held create's payload %v, want scope api_runs", payload)
	}
}

func TestPG_APIRunsTokenWithoutTrustLinkRefused(t *testing.T) {
	e := newAPIRunsEnv(t)
	e.apiRunsTrust(t, "ci-runs", "repo:org/ci", "")
	tok := e.mintAPIRuns(t, "repo:org/ci").Token
	if w := do(t, e.h.srv, http.MethodGet, "/api/v1/me", tok, ""); w.Code != http.StatusOK {
		t.Fatalf("GET /me with the token: %d %s, want 200", w.Code, w.Body.String())
	}
	if _, err := e.pool.Exec(context.Background(), `DELETE FROM inbound_trust_tokens`); err != nil {
		t.Fatal(err)
	}
	if w := do(t, e.h.srv, http.MethodGet, "/api/v1/me", tok, ""); w.Code != http.StatusForbidden || respReason(w) != "service_scope" {
		t.Errorf("GET /me without its link: %d %s, want 403 service_scope", w.Code, w.Body.String())
	}
}

func TestPG_APIRunsKindNeverRunsAsAPerson(t *testing.T) {
	e := newAPIRunsEnv(t)
	w := e.mintPersonal(t, e.sponsor, `{"name":"mine"}`)
	var minted types.APIToken
	if w.Code != http.StatusCreated || json.Unmarshal(w.Body.Bytes(), &minted) != nil {
		t.Fatalf("mint a personal token: %d %s", w.Code, w.Body.String())
	}
	if w := do(t, e.h.srv, http.MethodGet, "/api/v1/me", minted.Token, ""); w.Code != http.StatusOK {
		t.Fatalf("GET /me with a personal token: %d, want 200", w.Code)
	}
	if _, err := e.pool.Exec(context.Background(), `UPDATE api_tokens SET kind = 'api_runs' WHERE id = $1`, minted.ID); err != nil {
		t.Fatal(err)
	}
	if w := do(t, e.h.srv, http.MethodGet, "/api/v1/me", minted.Token, ""); w.Code != http.StatusUnauthorized {
		t.Errorf("GET /me with a person's api_runs token: %d %s, want 401 as an unknown token", w.Code, w.Body.String())
	}
}
