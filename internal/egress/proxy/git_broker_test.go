// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package proxy

import (
	"bytes"
	"encoding/base64"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/types"
)

// gitBrokerUpstream is one TLS server standing in for BOTH the control-plane mint
// route and the forge — redirectDial funnels every dial to a single addr, so the
// server routes by path: /api/v1/internal/credentials/mint mints a token (counting
// calls, to prove the per-grant cache), everything else is the git-smart-HTTP
// upstream (capturing the injected Authorization + rewritten path).
type gitBrokerUpstream struct {
	srv       *httptest.Server
	mu        sync.Mutex
	mintCalls int
	gitAuth   string // Authorization the upstream forge request carried
	gitPath   string
	gitHost   string // Host the upstream forge request carried
	gitURI    string // request-target as received, still percent-encoded
	gitQuery  string
	gitProto  string
	gitBody   []byte // body the forge received (proves byte-for-byte forwarding)
	gitHits   int
	// gitHeaders is the FULL header set the forge saw. gitAuth alone could not
	// see the leak: the lane stripped Authorization and forwarded every other
	// sandbox-set credential header (Private-Token, X-Api-Key, …) beside the
	// brokered Basic auth.
	gitHeaders http.Header
}

// newBrokerUpstream builds that server with mintJSON as the mint response body.
// Both broker lanes share it because both mint through the SAME control-plane
// route and differ only in the credential kind it answers with (github_token vs
// git_pat) — see newGitBrokerUpstream and newPATBrokerUpstream.
func newBrokerUpstream(t *testing.T, mintJSON string) *gitBrokerUpstream {
	t.Helper()
	u := &gitBrokerUpstream{}
	u.srv = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		u.mu.Lock()
		defer u.mu.Unlock()
		if r.URL.Path == "/api/v1/internal/credentials/mint" {
			u.mintCalls++
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, mintJSON)
			return
		}
		u.gitHits++
		u.gitAuth = r.Header.Get("Authorization")
		u.gitPath = r.URL.Path
		u.gitHost = r.Host
		u.gitURI = r.RequestURI
		u.gitQuery = r.URL.RawQuery
		u.gitProto = r.Header.Get("Git-Protocol")
		u.gitHeaders = r.Header.Clone()
		u.gitBody, _ = io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "application/x-git-upload-pack-advertisement")
		_, _ = io.WriteString(w, "git-pack-data")
	}))
	t.Cleanup(u.srv.Close)
	return u
}

// newGitBrokerUpstream mints the PRODUCTION github_token shape — no `username`
// key at all.
//
// internal/broker/broker_mint_kinds.go's mintGitHubToken leaves
// Minted.Username empty for this kind (internal/broker/broker.go: "Empty for
// github_token"; the caller authenticates as x-access-token), and
// internal/api serialises it as an empty string. A fixture that injected
// `"username":"x-access-token"` — a shape the broker never emits — would make
// the mask pin green while the rendering actually on the wire,
// base64("x-access-token:"+tok), went unregistered.
func newGitBrokerUpstream(t *testing.T, token string) *gitBrokerUpstream {
	t.Helper()
	exp := time.Now().Add(time.Hour).UTC().Format(time.RFC3339)
	return newBrokerUpstream(t,
		`{"kind":"github_token","token":"`+token+`","jti":"j","expires_at":"`+exp+`"}`)
}

// newGitBrokerProxyWithSpec is newGitBrokerProxy with the compiled policy
// spec overridable — TestGitBrokerPushPolicyOptOut uses it to turn on
// GitPushAnyBranch without a second, near-identical constructor.
func newGitBrokerProxyWithSpec(t *testing.T, grants map[string]uuid.UUID, upstreamAddr string, spec types.RunPolicySpec) (*Proxy, *syncBuf) {
	t.Helper()
	buf := &syncBuf{}
	sink := &decisionSink{out: buf, ch: make(chan queuedDecision, 64)}
	p := newProxy(Options{
		RunID:           uuid.New(),
		Policy:          CompilePolicy(spec),
		Sink:            sink,
		Resolver:        publicResolver{},
		Dial:            redirectDial(upstreamAddr),
		ControlPlaneURL: "https://wardynd.test:8080",
		RunToken:        newTokenSource("RUNTOK"),
		TLSClientConfig: testInsecureTLSConfig,
		ControlTLS:      testInsecureTLSConfig,
		GitGrants:       grants,
	})
	return p, buf
}

// newGitBrokerProxy builds a Proxy with the git-broker allowlist wired and both the
// control plane and github reachable at the single upstream (HTTPS so the mint
// forward and the github re-origination share one TLS server).
func newGitBrokerProxy(t *testing.T, grants map[string]uuid.UUID, upstreamAddr string) (*Proxy, *syncBuf) {
	t.Helper()
	return newGitBrokerProxyWithSpec(t, grants, upstreamAddr, types.RunPolicySpec{})
}

// TestGitBrokerClonesGrantedRepo: a granted repo's info/refs is re-originated to
// github with a Basic x-access-token:<token> auth (the sandbox's smuggled
// Authorization stripped), the path/query/Git-Protocol preserved, and the response
// streamed back. A following git-upload-pack reuses the cached token (one mint).
func TestGitBrokerClonesGrantedRepo(t *testing.T) {
	grantID := uuid.New()
	up := newGitBrokerUpstream(t, "gh-inst-token")
	// The allowlist key is the canonical lowercased "<org>/<repo>".
	p, _ := newGitBrokerProxy(t, map[string]uuid.UUID{"octocat/hello-world": grantID}, upstreamAddr(up.srv))

	// info/refs (note mixed-case in the request path — github is case-insensitive).
	rec := httptest.NewRecorder()
	req := mustLocalReq(t, http.MethodGet,
		"/wardyn/gh/octocat/Hello-World.git/info/refs?service=git-upload-pack", nil)
	req.Header.Set("Authorization", "Bearer SANDBOX-SMUGGLED")
	req.Header.Set("Git-Protocol", "version=2")
	p.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("info/refs status = %d body=%q", rec.Code, rec.Body.String())
	}
	if rec.Body.String() != "git-pack-data" {
		t.Fatalf("info/refs body = %q, want streamed git-pack-data", rec.Body.String())
	}
	wantAuth := "Basic " + base64.StdEncoding.EncodeToString([]byte("x-access-token:gh-inst-token"))
	if up.gitAuth != wantAuth {
		t.Fatalf("upstream Authorization = %q, want %q (Basic x-access-token; smuggled stripped)", up.gitAuth, wantAuth)
	}
	if up.gitAuth == "Bearer SANDBOX-SMUGGLED" {
		t.Fatal("sandbox-smuggled Authorization reached github")
	}
	if up.gitPath != "/octocat/hello-world.git/info/refs" {
		t.Fatalf("upstream path = %q", up.gitPath)
	}
	if up.gitQuery != "service=git-upload-pack" {
		t.Fatalf("upstream query = %q, want service preserved", up.gitQuery)
	}
	if up.gitProto != "version=2" {
		t.Fatalf("upstream Git-Protocol = %q, want version=2 preserved", up.gitProto)
	}

	// The following git-upload-pack POST must reuse the cached token — one mint for
	// the whole clone (mandatory for single-use approval-gated grants).
	rec2 := httptest.NewRecorder()
	req2 := mustLocalReq(t, http.MethodPost,
		"/wardyn/gh/octocat/Hello-World.git/git-upload-pack", strings.NewReader("0011command=fetch"))
	p.ServeHTTP(rec2, req2)
	if rec2.Code != http.StatusOK {
		t.Fatalf("git-upload-pack status = %d body=%q", rec2.Code, rec2.Body.String())
	}
	if up.mintCalls != 1 {
		t.Fatalf("mintCalls = %d, want 1 (token cached across info/refs + upload-pack)", up.mintCalls)
	}
}

// TestGitBrokerDeniesUngrantedRepo: a repo not in the allowlist is 403'd BEFORE any
// github URL is formed or token minted (repo is the unit of trust).
func TestGitBrokerDeniesUngrantedRepo(t *testing.T) {
	up := newGitBrokerUpstream(t, "unused")
	p, _ := newGitBrokerProxy(t, map[string]uuid.UUID{"octocat/hello-world": uuid.New()}, upstreamAddr(up.srv))

	rec := httptest.NewRecorder()
	req := mustLocalReq(t, http.MethodGet,
		"/wardyn/gh/attacker/evil.git/info/refs?service=git-upload-pack", nil)
	p.ServeHTTP(rec, req)

	if rec.Code != http.StatusForbidden {
		t.Fatalf("ungranted repo status = %d, want 403", rec.Code)
	}
	if up.gitHits != 0 {
		t.Fatalf("github upstream was hit %d times for an ungranted repo", up.gitHits)
	}
	if up.mintCalls != 0 {
		t.Fatalf("mint was called %d times for an ungranted repo (must not mint)", up.mintCalls)
	}
}

// TestGitBrokerReportsH2MismatchNotDialFailed is #382's App-broker case,
// beside the existing HTTP/2 peer tests (h2peer_test.go): github answering
// unnegotiated HTTP/2 on a clone must classify as
// builtin:upstream-protocol-mismatch with a 400, exactly as the LLM and plain
// lanes already do, not the generic builtin:dial-failed 502 this lane gave
// before roundTripUpstream's error arm called refuseH2Mismatch.
func TestGitBrokerReportsH2MismatchNotDialFailed(t *testing.T) {
	mintUp := newGitBrokerUpstream(t, "gh-inst-token")
	forgeAddr := startH2MismatchPeer(t)
	grantID := uuid.New()
	buf := &bytes.Buffer{}
	sink := &decisionSink{out: buf, ch: make(chan queuedDecision, 8)}
	p := newProxy(Options{
		RunID:           uuid.New(),
		Policy:          CompilePolicy(types.RunPolicySpec{}),
		Sink:            sink,
		Resolver:        publicResolver{},
		Dial:            splitDial(upstreamAddr(mintUp.srv), forgeAddr),
		ControlPlaneURL: "https://wardynd.test:8080",
		RunToken:        newTokenSource("RUNTOK"),
		TLSClientConfig: testInsecureTLSConfig,
		ControlTLS:      testInsecureTLSConfig,
		GitGrants:       map[string]uuid.UUID{"octocat/hello-world": grantID},
	})

	rec := httptest.NewRecorder()
	req := mustLocalReq(t, http.MethodGet,
		"/wardyn/gh/octocat/hello-world.git/info/refs?service=git-upload-pack", nil)
	p.ServeHTTP(rec, req)

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400 (body %q)", rec.Code, rec.Body.String())
	}
	if got := denyBody(rec); !strings.Contains(got, "peer answered HTTP/2") {
		t.Errorf("body = %q, want the h2-mismatch sentence", got)
	}
	d := findDecision(t, buf, ruleSourceUpstreamProtocolMismatch)
	if d.Via != viaDirect {
		t.Errorf("via = %q, want %q", d.Via, viaDirect)
	}
}

// TestGitBrokerRejectsBadRequests: traversal / short / unknown-verb / bad-service
// requests never reach github, whether they 403 (matched-repo, bad rest) or 404
// (malformed path that doesn't even parse to a key).
func TestGitBrokerRejectsBadRequests(t *testing.T) {
	grants := map[string]uuid.UUID{"octocat/hello-world": uuid.New()}
	cases := []struct {
		name   string
		method string
		path   string
	}{
		{"traversal", http.MethodGet, "/wardyn/gh/octocat/../secret.git/info/refs?service=git-upload-pack"},
		{"too-short", http.MethodGet, "/wardyn/gh/onlyorg"},
		{"bad-service", http.MethodGet, "/wardyn/gh/octocat/Hello-World.git/info/refs?service=evil"},
		{"unknown-verb", http.MethodPost, "/wardyn/gh/octocat/Hello-World.git/git-evil-pack"},
		{"info-refs-wrong-method", http.MethodPost, "/wardyn/gh/octocat/Hello-World.git/info/refs?service=git-upload-pack"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			up := newGitBrokerUpstream(t, "unused")
			p, _ := newGitBrokerProxy(t, grants, upstreamAddr(up.srv))
			rec := httptest.NewRecorder()
			p.ServeHTTP(rec, mustLocalReq(t, tc.method, tc.path, nil))
			if rec.Code == http.StatusOK {
				t.Fatalf("%s: status = 200, want a rejection", tc.name)
			}
			if up.gitHits != 0 {
				t.Fatalf("%s: github upstream was hit for a rejected request", tc.name)
			}
		})
	}
}

// push branch-namespace confinement

// pkt frames one git pkt-line: 4 hex length digits that count themselves.
func pkt(s string) string { return fmt.Sprintf("%04x%s", len(s)+4, s) }

const (
	zeroOID  = "0000000000000000000000000000000000000000"
	someOID  = "1111111111111111111111111111111111111111"
	otherOID = "2222222222222222222222222222222222222222"
	// firstCaps is the "\0<capability-list>" suffix git puts on the FIRST command.
	firstCaps = "\x00report-status side-band-64k agent=git/2.45.0\n"
)

// TestReceivePackCommandParser: the pkt-line command-section parser accepts ONLY
// ref updates inside the run's namespace and fails closed on everything else.
func TestReceivePackCommandParser(t *testing.T) {
	const prefix = "refs/heads/wardyn/run-1/"
	inNS := prefix + "feature"

	var oversized strings.Builder
	for i := 0; i < 600; i++ { // ~136 B/command => well past the 64 KiB cap
		oversized.WriteString(pkt(fmt.Sprintf("%s %s %sb%03d\n", someOID, otherOID, prefix, i)))
	}

	cases := []struct {
		name    string
		section string
		wantErr string // "" == must be accepted
	}{
		{"in-namespace", pkt(someOID+" "+otherOID+" "+inNS+firstCaps) + "0000", ""},
		{"caps-suffix-stripped-not-treated-as-ref",
			pkt(zeroOID+" "+otherOID+" "+inNS+"\x00report-status refs/heads/main\n") + "0000", ""},
		{"delete-inside-namespace", pkt(someOID+" "+zeroOID+" "+inNS+firstCaps) + "0000", ""},
		{"shallow-line-then-command",
			pkt("shallow "+someOID+"\n") + pkt(someOID+" "+otherOID+" "+inNS+firstCaps) + "0000", ""},
		{"multi-ref-all-inside",
			pkt(someOID+" "+otherOID+" "+prefix+"a"+firstCaps) + pkt(someOID+" "+otherOID+" "+prefix+"b\n") + "0000", ""},

		{"default-branch", pkt(someOID+" "+otherOID+" refs/heads/main"+firstCaps) + "0000", "outside this run's branch namespace"},
		{"other-run-namespace", pkt(someOID+" "+otherOID+" refs/heads/wardyn/run-2/x"+firstCaps) + "0000", "outside this run's branch namespace"},
		{"tag", pkt(someOID+" "+otherOID+" refs/tags/v1"+firstCaps) + "0000", "outside this run's branch namespace"},
		{"pull-ref", pkt(someOID+" "+otherOID+" refs/pull/1/head"+firstCaps) + "0000", "outside this run's branch namespace"},
		{"namespace-root-has-no-branch", pkt(someOID+" "+otherOID+" "+prefix+firstCaps) + "0000", "outside this run's branch namespace"},
		{"multi-ref-mixed-rejects-whole-push",
			pkt(someOID+" "+otherOID+" "+inNS+firstCaps) + pkt(someOID+" "+otherOID+" refs/heads/main\n") + "0000",
			"outside this run's branch namespace"},
		{"delete-outside-namespace",
			pkt(someOID+" "+zeroOID+" refs/heads/main"+firstCaps) + "0000", "outside this run's branch namespace"},
		{"traversal-refname",
			pkt(someOID+" "+otherOID+" "+prefix+"../../heads/main"+firstCaps) + "0000", "malformed refname"},
		{"embedded-second-ref",
			pkt(someOID+" "+otherOID+" "+inNS+" refs/heads/main"+firstCaps) + "0000", "malformed refname"},
		// The ref-name rule is adoscope.CheckRefName, shared with the REST
		// refs door: every character git's check-ref-format forbids is refused
		// here too, inside the namespace, where the prefix test cannot help.
		{"caret-refname", pkt(someOID+" "+otherOID+" "+inNS+"^{}"+firstCaps) + "0000", "malformed refname"},
		{"tilde-refname", pkt(someOID+" "+otherOID+" "+inNS+"~1"+firstCaps) + "0000", "malformed refname"},
		{"colon-refname", pkt(someOID+" "+otherOID+" "+inNS+":refs/heads/main"+firstCaps) + "0000", "malformed refname"},
		{"backslash-refname", pkt(someOID+" "+otherOID+" "+inNS+`\x`+firstCaps) + "0000", "malformed refname"},
		{"glob-refname", pkt(someOID+" "+otherOID+" "+inNS+"*"+firstCaps) + "0000", "malformed refname"},
		// An embedded LF/CR is the shape that smuggles a second command past a
		// line-oriented reader. Both stay INSIDE the namespace, so only the
		// control-character check can refuse them — the prefix test cannot.
		{"embedded-newline-refname",
			pkt(someOID+" "+otherOID+" "+inNS+"\nrefs/heads/main"+firstCaps) + "0000", "control character"},
		{"embedded-cr-refname",
			pkt(someOID+" "+otherOID+" "+inNS+"\rrefs/heads/main"+firstCaps) + "0000", "control character"},
		// A NUL rides the FIRST command only: on a later line a forge whose
		// parser is not git's could read the ref after it instead.
		{"nul-on-second-command",
			pkt(someOID+" "+otherOID+" "+inNS+firstCaps) + pkt(someOID+" "+otherOID+" "+prefix+"b\x00refs/heads/main\n") + "0000",
			"a NUL is allowed only on the first command"},
		{"nul-on-shallow-line",
			pkt("shallow "+someOID+"\x00refs/heads/main\n") + pkt(someOID+" "+otherOID+" "+inNS+firstCaps) + "0000",
			"a NUL is allowed only on the first command"},
		{"push-cert", pkt("push-cert"+firstCaps) + "0000", "unsupported receive-pack command"},
		{"malformed-length", "zzzz" + "0000", "malformed pkt-line length"},
		{"delim-pkt", "0001" + "0000", "unexpected pkt-line length"},
		{"truncated-payload", "0040" + someOID, "truncated pkt-line"},
		{"no-flush-pkt", pkt(someOID + " " + otherOID + " " + inNS + firstCaps), "unreadable pkt-line length"},
		{"oversized-command-section", oversized.String() + "0000", "exceeds"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			head, err := readReceivePackCommands(strings.NewReader(tc.section), prefix)
			if tc.wantErr == "" {
				if err != nil {
					t.Fatalf("readReceivePackCommands: unexpected error %v", err)
				}
				if string(head) != tc.section {
					t.Fatalf("buffered section = %q, want the input verbatim", head)
				}
				return
			}
			if err == nil {
				t.Fatalf("readReceivePackCommands: want error containing %q, got nil", tc.wantErr)
			}
			if !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("error = %v, want it to contain %q", err, tc.wantErr)
			}
		})
	}
}

// TestReceivePackParserStopsAtFlushPkt: the parser consumes the command section
// and NOT one byte more — the packfile is left on the reader for streaming, and
// the buffered head + the remainder reassemble the original body byte-for-byte.
func TestReceivePackParserStopsAtFlushPkt(t *testing.T) {
	const prefix = "refs/heads/wardyn/run-1/"
	section := pkt(someOID+" "+otherOID+" "+prefix+"feature"+firstCaps) + "0000"
	pack := "PACK\x00\x02\x00\x00\x00\x01\xff\xfe binary bytes \x00\x00"

	body := strings.NewReader(section + pack)
	head, err := readReceivePackCommands(body, prefix)
	if err != nil {
		t.Fatalf("readReceivePackCommands: %v", err)
	}
	if string(head) != section {
		t.Fatalf("buffered head = %q, want the command section verbatim", head)
	}
	rest, err := io.ReadAll(body)
	if err != nil {
		t.Fatalf("read remainder: %v", err)
	}
	if string(rest) != pack {
		t.Fatalf("remainder = %q, want the packfile untouched", rest)
	}
}

// TestBranchNSEnforcedEnv: the opt-OUT env parses loudly — ON when unset (the
// default posture), off only on an explicit disable word, on for enable words,
// and FAIL CLOSED (on) for garbage.
func TestBranchNSEnforcedEnv(t *testing.T) {
	for _, tc := range []struct {
		val  string
		want bool
	}{
		{"", true},    // unset => enforce (agent-run names the run branch)
		{"   ", true}, // whitespace-only is still "unset"
		{"off", false}, {"0", false}, {"false", false}, {"disabled", false}, {"none", false},
		{"1", true}, {"true", true}, {"on", true}, {"enforce", true},
		{"maybe", true}, // garbage => enforce, never silently off
	} {
		t.Run("val="+tc.val, func(t *testing.T) {
			t.Setenv(envEnforceBranchNS, tc.val)
			if got := BranchNSEnforced(); got != tc.want {
				t.Fatalf("BranchNSEnforced(%q) = %v, want %v", tc.val, got, tc.want)
			}
		})
	}
}

// TestBranchNSScopes pins branchNSScopes' {app,pat} grammar directly — both
// lanes together, not just the App lane TestBranchNSEnforcedEnv covers —
// including every fail-CLOSED edge the doc comment promises: a bare garbage
// word, a bare value mixed with a scoped part, an unrecognized scope name,
// an empty word or scope, a non-comma separator, and the same scope named
// twice with disagreeing words. Every fail-closed case wants (true, true):
// a garbage value must never leave EITHER lane weaker than its default.
//
// This is the guard review round PR #1248 found unpinned (finding F2):
// mutating either fail-closed exit — the bare-garbage arm at branchNSScopes'
// `!ok` check, or the duplicate-disagreement check in its scoped-parsing
// loop — left the whole existing suite green. Both mutations are called out
// below so a future revert of either one is caught here first.
func TestBranchNSScopes(t *testing.T) {
	for _, tc := range []struct {
		val          string
		wantApp      bool
		wantPat      bool
		failsClosed  bool // documents the case as one of the "anything else" arms
		mutantCaught string
	}{
		{val: "", wantApp: true, wantPat: false},
		{val: "   ", wantApp: true, wantPat: false}, // whitespace-only is still "unset"
		{val: "on", wantApp: true, wantPat: false},  // bare word: App lane ONLY
		{val: "off", wantApp: false, wantPat: false},
		{val: "pat:on", wantApp: true, wantPat: true}, // App keeps its default; PAT set explicitly
		{val: "pat:off", wantApp: true, wantPat: false},
		{val: "app:off,pat:on", wantApp: false, wantPat: true},
		{val: "app:on,pat:off", wantApp: true, wantPat: false},
		{val: "pat:on,pat:on", wantApp: true, wantPat: true}, // duplicate AGREEING: not a failure
		{val: " APP : OFF , PAT : ON ", wantApp: false, wantPat: true},

		// Bare garbage: branchNSScopes' `!ok` exit on the bare-value path.
		// M3 (reviewer's mutation): replacing that path's
		// `return branchNSFailClosed(raw)` with `return true, pat` makes
		// this case read (true, false) instead of (true, true) — caught below.
		{val: "maybe", wantApp: true, wantPat: true, failsClosed: true, mutantCaught: "M3"},

		// A bare value mixed with a scoped part: "off" alone would be bare,
		// but the presence of "pat:on" routes the WHOLE value through the
		// scoped parser, where "off" (no ":") fails `!cut`.
		{val: "off,pat:on", wantApp: true, wantPat: true, failsClosed: true},

		// An empty word after the scope's colon.
		{val: "app:", wantApp: true, wantPat: true, failsClosed: true},
		{val: "app:off,", wantApp: true, wantPat: true, failsClosed: true}, // trailing empty part
		// An unrecognized scope name.
		{val: "git:off", wantApp: true, wantPat: true, failsClosed: true},
		// A space instead of a comma between two scope:word pairs — read as
		// ONE part, so the word half becomes "off pat:on", unrecognized.
		{val: "app:off pat:on", wantApp: true, wantPat: true, failsClosed: true},

		// Duplicate DISAGREEING: the one case that exercises the dup-check
		// specifically (every other failsClosed case above never reaches it).
		// M4 (reviewer's mutation): disabling branchNSScopes' duplicate-scope
		// disagreement check (`if prev, dup := set[scope]; dup && prev != v`)
		// makes this last-wins ("pat:off" overwrites "pat:on" in the map),
		// reading (true, false) instead of the fail-closed (true, true) —
		// caught below.
		{val: "pat:on,pat:off", wantApp: true, wantPat: true, failsClosed: true, mutantCaught: "M4"},
	} {
		t.Run("val="+tc.val, func(t *testing.T) {
			t.Setenv(envEnforceBranchNS, tc.val)
			gotApp, gotPat := branchNSScopes()
			if gotApp != tc.wantApp || gotPat != tc.wantPat {
				extra := ""
				if tc.mutantCaught != "" {
					extra = " (this case is " + tc.mutantCaught + "'s pin)"
				}
				t.Fatalf("branchNSScopes(%q) = (%v, %v), want (%v, %v)%s",
					tc.val, gotApp, gotPat, tc.wantApp, tc.wantPat, extra)
			}
			if tc.failsClosed && !(gotApp && gotPat) {
				t.Fatalf("branchNSScopes(%q) is documented as a fail-closed case but did not enforce both lanes: (%v, %v)", tc.val, gotApp, gotPat)
			}
		})
	}
}

// TestGitBrokerDeniesOutOfNamespacePush: with enforcement on, a push to a branch
// outside `wardyn/<run-id>/*` is 403'd BEFORE the token is minted and before any
// byte reaches github; audit gets a brokered:git:branch-ns deny row.
func TestGitBrokerDeniesOutOfNamespacePush(t *testing.T) {
	t.Setenv(envEnforceBranchNS, "1")
	up := newGitBrokerUpstream(t, "gh-inst-token")
	p, sink := newGitBrokerProxy(t, map[string]uuid.UUID{"octocat/hello-world": uuid.New()}, upstreamAddr(up.srv))

	body := pkt(someOID+" "+otherOID+" refs/heads/main"+firstCaps) + "0000" + "PACKDATA"
	rec := httptest.NewRecorder()
	p.ServeHTTP(rec, mustLocalReq(t, http.MethodPost,
		"/wardyn/gh/octocat/Hello-World.git/git-receive-pack", strings.NewReader(body)))

	if rec.Code != http.StatusForbidden {
		t.Fatalf("status = %d, want 403 (body %q)", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "refs/heads/main") ||
		!strings.Contains(rec.Body.String(), "refs/heads/wardyn/"+p.runID.String()+"/") {
		t.Fatalf("body = %q, want it to name the offending ref and the allowed namespace", rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), "gh-inst-token") {
		t.Fatal("the installation token leaked into the denial body")
	}
	if up.gitHits != 0 {
		t.Fatalf("github upstream was hit %d times for a denied push", up.gitHits)
	}
	if up.mintCalls != 0 {
		t.Fatalf("mint was called %d times for a denied push (deny must precede the mint)", up.mintCalls)
	}
	if !strings.Contains(sink.String(), ruleSourceGitRef) || !strings.Contains(sink.String(), `"decision":"deny"`) {
		t.Fatalf("decision log = %q, want a %s deny row", sink.String(), ruleSourceGitRef)
	}
}

// TestGitBrokerForwardsInNamespacePush: an in-namespace push is forwarded, and the
// buffered command section + streamed packfile arrive byte-for-byte identical.
func TestGitBrokerForwardsInNamespacePush(t *testing.T) {
	t.Setenv(envEnforceBranchNS, "on")
	up := newGitBrokerUpstream(t, "gh-inst-token")
	p, _ := newGitBrokerProxy(t, map[string]uuid.UUID{"octocat/hello-world": uuid.New()}, upstreamAddr(up.srv))

	ref := "refs/heads/wardyn/" + p.runID.String() + "/feature"
	body := pkt(someOID+" "+otherOID+" "+ref+firstCaps) + "0000" +
		"PACK\x00\x02\x00\x00\x00\x01\xff\xfe\x00 binary"
	rec := httptest.NewRecorder()
	p.ServeHTTP(rec, mustLocalReq(t, http.MethodPost,
		"/wardyn/gh/octocat/Hello-World.git/git-receive-pack", strings.NewReader(body)))

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body %q)", rec.Code, rec.Body.String())
	}
	if string(up.gitBody) != body {
		t.Fatalf("upstream body = %q, want the request forwarded byte-for-byte (%q)", up.gitBody, body)
	}
}

// TestGitBrokerRejectsEncodedPushWhenEnforcing: a content-encoded push body cannot
// be ref-checked, so it is refused rather than waved through unparsed.
func TestGitBrokerRejectsEncodedPushWhenEnforcing(t *testing.T) {
	t.Setenv(envEnforceBranchNS, "1")
	up := newGitBrokerUpstream(t, "gh-inst-token")
	p, _ := newGitBrokerProxy(t, map[string]uuid.UUID{"octocat/hello-world": uuid.New()}, upstreamAddr(up.srv))

	req := mustLocalReq(t, http.MethodPost,
		"/wardyn/gh/octocat/Hello-World.git/git-receive-pack", strings.NewReader("gzipped-bytes"))
	req.Header.Set("Content-Encoding", "gzip")
	rec := httptest.NewRecorder()
	p.ServeHTTP(rec, req)

	if rec.Code != http.StatusUnsupportedMediaType {
		t.Fatalf("status = %d, want 415", rec.Code)
	}
	if up.gitHits != 0 {
		t.Fatalf("github upstream was hit for an unparseable push body")
	}
}

// TestGitBrokerEnforcesPushByDefault: confinement is DEFAULT-ON — with the env
// unset an out-of-namespace push is refused before the mint, and nothing reaches
// github. agent-run puts the agent on `wardyn/<run-id>/work` (name_run_branch), so
// the compliant push is the one a stock run makes. This pins the default posture;
// TestGitBrokerPushOptOut covers the escape hatch.
func TestGitBrokerEnforcesPushByDefault(t *testing.T) {
	t.Setenv(envEnforceBranchNS, "") // never inherit an operator's setting
	up := newGitBrokerUpstream(t, "gh-inst-token")
	p, sink := newGitBrokerProxy(t, map[string]uuid.UUID{"octocat/hello-world": uuid.New()}, upstreamAddr(up.srv))

	body := pkt(someOID+" "+otherOID+" refs/heads/main"+firstCaps) + "0000" + "PACKDATA"
	rec := httptest.NewRecorder()
	p.ServeHTTP(rec, mustLocalReq(t, http.MethodPost,
		"/wardyn/gh/octocat/Hello-World.git/git-receive-pack", strings.NewReader(body)))

	if rec.Code != http.StatusForbidden {
		t.Fatalf("status = %d, want 403 (enforcement is ON by default); body=%q", rec.Code, rec.Body.String())
	}
	if up.gitHits != 0 || up.mintCalls != 0 {
		t.Fatalf("upstream hits=%d mints=%d, want 0/0 for a push denied by the default posture", up.gitHits, up.mintCalls)
	}
	if !strings.Contains(sink.String(), ruleSourceGitRef) {
		t.Fatalf("decision log = %q, want a %s deny row", sink.String(), ruleSourceGitRef)
	}
}

// TestGitBrokerPushOptOut: `=false` is the documented escape hatch — an operator
// whose images predate the run branch gets the old streamed-through behaviour
// (and fetch/clone are never touched in either posture).
func TestGitBrokerPushOptOut(t *testing.T) {
	t.Setenv(envEnforceBranchNS, "false")
	up := newGitBrokerUpstream(t, "gh-inst-token")
	p, sink := newGitBrokerProxy(t, map[string]uuid.UUID{"octocat/hello-world": uuid.New()}, upstreamAddr(up.srv))

	body := pkt(someOID+" "+otherOID+" refs/heads/main"+firstCaps) + "0000" + "PACKDATA"
	rec := httptest.NewRecorder()
	p.ServeHTTP(rec, mustLocalReq(t, http.MethodPost,
		"/wardyn/gh/octocat/Hello-World.git/git-receive-pack", strings.NewReader(body)))

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (enforcement opted out)", rec.Code)
	}
	if string(up.gitBody) != body {
		t.Fatalf("upstream body = %q, want the unenforced push streamed through unchanged", up.gitBody)
	}
	// The opt-out must be VISIBLE after the fact. Until this row existed, a push
	// forwarded unparsed and a push the parser cleared produced the identical
	// audit record ("brokered:git" allow), so a run on an opted-out proxy was
	// indistinguishable from a confined one without inspecting the sidecar's env.
	if !strings.Contains(sink.String(), ruleSourceGitNSOff) {
		t.Fatalf("decision log = %q, want an unparsed push to carry rule_source %s", sink.String(), ruleSourceGitNSOff)
	}
}

// TestGitBrokerPushRuleSourceDistinguishesPosture is the other half of the row
// above: an ENFORCED, in-namespace push must keep the ordinary "brokered:git"
// source, and a fetch must too. If both postures shared one value the row would
// prove nothing.
func TestGitBrokerPushRuleSourceDistinguishesPosture(t *testing.T) {
	t.Setenv(envEnforceBranchNS, "on")
	up := newGitBrokerUpstream(t, "gh-inst-token")
	p, sink := newGitBrokerProxy(t, map[string]uuid.UUID{"octocat/hello-world": uuid.New()}, upstreamAddr(up.srv))

	ref := "refs/heads/wardyn/" + p.runID.String() + "/feature"
	body := pkt(someOID+" "+otherOID+" "+ref+firstCaps) + "0000" + "PACKDATA"
	rec := httptest.NewRecorder()
	p.ServeHTTP(rec, mustLocalReq(t, http.MethodPost,
		"/wardyn/gh/octocat/Hello-World.git/git-receive-pack", strings.NewReader(body)))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 for an in-namespace push", rec.Code)
	}
	if strings.Contains(sink.String(), ruleSourceGitNSOff) {
		t.Fatalf("decision log = %q, want NO %s row for a push the parser actually cleared",
			sink.String(), ruleSourceGitNSOff)
	}
	if !strings.Contains(sink.String(), `"rule_source":"`+ruleSourceGit+`"`) {
		t.Fatalf("decision log = %q, want the ordinary %s allow row", sink.String(), ruleSourceGit)
	}
}

// TestGitBrokerPushPolicyOptOut is TestGitBrokerPushOptOut's per-run
// counterpart: the SAME escape hatch, reached through the policy field
// (git_push_any_branch) instead of the deployment-wide env — for a sandbox a
// human drives through an external tool that names its own branches, where
// flipping a whole proxy process's env would be both too wide (every run on
// it) and not that run's operator's call to make.
func TestGitBrokerPushPolicyOptOut(t *testing.T) {
	t.Setenv(envEnforceBranchNS, "1") // deployment-wide enforcement stays ON
	up := newGitBrokerUpstream(t, "gh-inst-token")
	p, sink := newGitBrokerProxyWithSpec(t, map[string]uuid.UUID{"octocat/hello-world": uuid.New()},
		upstreamAddr(up.srv), types.RunPolicySpec{GitPushAnyBranch: true})

	body := pkt(someOID+" "+otherOID+" refs/heads/main"+firstCaps) + "0000" + "PACKDATA"
	rec := httptest.NewRecorder()
	p.ServeHTTP(rec, mustLocalReq(t, http.MethodPost,
		"/wardyn/gh/octocat/Hello-World.git/git-receive-pack", strings.NewReader(body)))

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (this run's policy opts out of branch-namespace confinement); body=%q", rec.Code, rec.Body.String())
	}
	if string(up.gitBody) != body {
		t.Fatalf("upstream body = %q, want the push streamed through unchanged", up.gitBody)
	}
	if !strings.Contains(sink.String(), ruleSourceGitNSOff) {
		t.Fatalf("decision log = %q, want the per-run opt-out to carry rule_source %s, same as the env opt-out", sink.String(), ruleSourceGitNSOff)
	}
}

// TestGitBrokerPushPolicyOptOutFalse is the negative control: with
// GitPushAnyBranch false (the default zero value), an out-of-namespace push
// is refused exactly as it would be with no such field at all — it only ever
// turns confinement OFF, never adds a new way to turn it on.
func TestGitBrokerPushPolicyOptOutFalse(t *testing.T) {
	t.Setenv(envEnforceBranchNS, "1")
	up := newGitBrokerUpstream(t, "gh-inst-token")
	p, sink := newGitBrokerProxyWithSpec(t, map[string]uuid.UUID{"octocat/hello-world": uuid.New()},
		upstreamAddr(up.srv), types.RunPolicySpec{GitPushAnyBranch: false})

	body := pkt(someOID+" "+otherOID+" refs/heads/main"+firstCaps) + "0000" + "PACKDATA"
	rec := httptest.NewRecorder()
	p.ServeHTTP(rec, mustLocalReq(t, http.MethodPost,
		"/wardyn/gh/octocat/Hello-World.git/git-receive-pack", strings.NewReader(body)))

	if rec.Code != http.StatusForbidden {
		t.Fatalf("status = %d, want 403 (git_push_any_branch:false must not weaken the default posture)", rec.Code)
	}
	if !strings.Contains(sink.String(), ruleSourceGitRef) {
		t.Fatalf("decision log = %q, want a %s deny row", sink.String(), ruleSourceGitRef)
	}
	if up.gitHits != 0 {
		t.Fatalf("github upstream was hit %d times for a denied push", up.gitHits)
	}
}

// TestGitBrokerMintedTokenIsMaskRegistered pins the defense-in-depth the git
// broker was missing: the injector registers every credential it resolves with
// the process-global secret registry (inject.go), which is what httpError's
// maskDecisionBytes reads before writing an error to the SANDBOX — but the
// installation token minted on this route was never registered, so nothing in
// the mask path knew the bytes. No live leak was found; "no path today" is a
// property of the current call sites, not of the token.
func TestGitBrokerMintedTokenIsMaskRegistered(t *testing.T) {
	const tok = "ghs_masktest_0123456789"
	up := newGitBrokerUpstream(t, tok)
	p, _ := newGitBrokerProxy(t, map[string]uuid.UUID{"octocat/hello-world": uuid.New()}, upstreamAddr(up.srv))

	rec := httptest.NewRecorder()
	p.ServeHTTP(rec, mustLocalReq(t, http.MethodGet,
		"/wardyn/gh/octocat/Hello-World.git/info/refs?service=git-upload-pack", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body %q)", rec.Code, rec.Body.String())
	}
	if got := string(maskDecisionBytes([]byte("upstream said: " + tok))); strings.Contains(got, tok) {
		t.Fatalf("maskDecisionBytes = %q — a minted installation token must be redactable from sandbox-visible text", got)
	}
}

// TestBrokerMintRefusesBrokeredGitGrant closes the in-sandbox token bypass.
// WARDYN_GITHUB_GRANT_ID rides the agent env, and the local mint route is
// unauthenticated, so without this guard a single
// `curl -XPOST .../wardyn/v1/credentials/mint -d '{"grant_id":"'$WARDYN_GITHUB_GRANT_ID'"}'`
// would hand the sandbox a live ghs_ installation token — and, because an
// approval-gated grant is single-use, also burn the broker's one mint out from
// under the run's own clone/push.
//
// The four cases below are the whole contract: refuse the brokered grant, refuse
// it through the exact parser the control plane uses, keep every OTHER grant
// minting, and stay fail-OPEN on a body no decoder can read.
func TestBrokerMintRefusesBrokeredGitGrant(t *testing.T) {
	brokered := uuid.New()
	up := newGitBrokerUpstream(t, "gh-inst-token")
	p, _ := newGitBrokerProxy(t, map[string]uuid.UUID{"octocat/hello-world": brokered}, upstreamAddr(up.srv))

	mint := func(body string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		req := mustLocalReq(t, http.MethodPost, routeMint, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		p.ServeHTTP(rec, req)
		return rec
	}

	// (a) the brokered grant itself: 403, and the upstream mint is never called
	// (so the single-use grant is not consumed either).
	if rec := mint(`{"grant_id":"` + brokered.String() + `"}`); rec.Code != http.StatusForbidden {
		t.Fatalf("brokered grant mint status = %d, want 403 (body=%q)", rec.Code, rec.Body.String())
	}
	if up.mintCalls != 0 {
		t.Fatalf("mint was called %d times for a brokered grant; the refusal must precede the forward", up.mintCalls)
	}

	// (b) PARSER PARITY. The control plane decodes with json.Decoder.Decode, which
	// stops at the end of the first JSON value and IGNORES trailing bytes — it
	// would happily mint this. A json.Unmarshal here would have errored and, under
	// fail-open, waved it straight through. Same decoder, same verdict.
	if rec := mint(`{"grant_id":"` + brokered.String() + `"} trailing garbage`); rec.Code != http.StatusForbidden {
		t.Fatalf("trailing-garbage brokered mint status = %d, want 403 — decoder parity with the control plane broken", rec.Code)
	}
	if up.mintCalls != 0 {
		t.Fatalf("mint was called %d times for a trailing-garbage brokered body", up.mintCalls)
	}

	// (c) NOT a blanket kill switch: any other grant (api_key / git_pat / ssh_key,
	// or a github grant for a repo this run was never granted) still mints.
	if rec := mint(`{"grant_id":"` + uuid.New().String() + `"}`); rec.Code != http.StatusOK {
		t.Fatalf("non-brokered grant mint status = %d, want 200 (body=%q)", rec.Code, rec.Body.String())
	}
	if up.mintCalls != 1 {
		t.Fatalf("mintCalls = %d, want 1 (the non-brokered grant must reach the control plane)", up.mintCalls)
	}

	// (d) FAIL-OPEN PIN — do not "harden" this into fail-closed. A body neither
	// decoder can read cannot name a brokered grant the control plane would accept
	// (it 400s), so 403ing here would only mask the control plane's own error for
	// a legitimately-malformed caller. It must be FORWARDED.
	if rec := mint(`{"grant_id":`); rec.Code == http.StatusForbidden {
		t.Fatal("an undecodable mint body was refused locally; the guard must fail OPEN and let the control plane answer")
	}
	if up.mintCalls != 2 {
		t.Fatalf("mintCalls = %d, want 2 (the undecodable body must still be forwarded)", up.mintCalls)
	}
}

// gitBrokerApprovalUpstream stands in for the control plane's mint + approval
// routes for the 409-approval-pending case: the FIRST mint 409s with an
// approval_id, GET /internal/approvals/{id} reports PENDING approvePollsBefore
// times and then APPROVED, and the SECOND mint (the broker's own re-mint after
// approval) succeeds. Every other path (github re-origination) behaves like
// gitBrokerUpstream.
type gitBrokerApprovalUpstream struct {
	srv               *httptest.Server
	approvalID        uuid.UUID
	approvePollsAfter int // polls before the approval flips to APPROVED

	mu        sync.Mutex
	mintCalls int
	pollCalls int
	gitAuth   string // Authorization the re-originated github request carried
}

func newGitBrokerApprovalUpstream(t *testing.T, token string, approvalID uuid.UUID, approvePollsAfter int) *gitBrokerApprovalUpstream {
	t.Helper()
	u := &gitBrokerApprovalUpstream{approvalID: approvalID, approvePollsAfter: approvePollsAfter}
	u.srv = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		u.mu.Lock()
		defer u.mu.Unlock()
		switch {
		case r.URL.Path == "/api/v1/internal/credentials/mint":
			u.mintCalls++
			w.Header().Set("Content-Type", "application/json")
			if u.mintCalls == 1 {
				w.WriteHeader(http.StatusConflict)
				_, _ = io.WriteString(w, `{"approval_id":"`+u.approvalID.String()+`"}`)
				return
			}
			exp := time.Now().Add(time.Hour).UTC().Format(time.RFC3339)
			_, _ = io.WriteString(w, `{"kind":"github_token","token":"`+token+`","username":"x-access-token","expires_at":"`+exp+`"}`)
		case strings.HasPrefix(r.URL.Path, "/api/v1/internal/approvals/"):
			u.pollCalls++
			state := "PENDING"
			if u.pollCalls > u.approvePollsAfter {
				state = "APPROVED"
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"id":"`+u.approvalID.String()+`","state":"`+state+`"}`)
		default:
			u.gitAuth = r.Header.Get("Authorization")
			w.Header().Set("Content-Type", "application/x-git-upload-pack-advertisement")
			_, _ = io.WriteString(w, "git-pack-data")
		}
	}))
	t.Cleanup(u.srv.Close)
	return u
}

// TestGitBrokerPollsPendingApproval: the first clone against an
// approval-gated github_token grant meets the control plane's 409 before a
// human could possibly have approved it, so the broker must poll the same
// approval server-side and re-mint once it clears, succeeding the original
// request — not 502 outright (no wait, no retry), which would fail the
// documented quickstart's first clone every time.
func TestGitBrokerPollsPendingApproval(t *testing.T) {
	orig := gitApprovalPollInterval
	gitApprovalPollInterval = 5 * time.Millisecond
	t.Cleanup(func() { gitApprovalPollInterval = orig })

	grantID := uuid.New()
	approvalID := uuid.New()
	up := newGitBrokerApprovalUpstream(t, "gh-inst-token-after-approval", approvalID, 2 /* PENDING twice, then APPROVED */)
	p, _ := newGitBrokerProxy(t, map[string]uuid.UUID{"octocat/hello-world": grantID}, upstreamAddr(up.srv))

	rec := httptest.NewRecorder()
	req := mustLocalReq(t, http.MethodGet,
		"/wardyn/gh/octocat/Hello-World.git/info/refs?service=git-upload-pack", nil)
	p.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 once the approval clears (body=%q)", rec.Code, rec.Body.String())
	}
	wantAuth := "Basic " + base64.StdEncoding.EncodeToString([]byte("x-access-token:gh-inst-token-after-approval"))
	if up.gitAuth != wantAuth {
		t.Fatalf("upstream Authorization = %q, want %q (the post-approval token)", up.gitAuth, wantAuth)
	}
	if up.mintCalls != 2 {
		t.Fatalf("mintCalls = %d, want 2 (initial 409 + re-mint after approval)", up.mintCalls)
	}
	if up.pollCalls < 3 {
		t.Fatalf("pollCalls = %d, want >= 3 (two PENDING + the APPROVED that releases it)", up.pollCalls)
	}
}

// The GitHub lane forwards only the query a smart-HTTP request needs (the
// service on refs discovery, nothing on a pack POST) and never a method
// override.
func TestGitBrokerForwardsOnlyTheServiceQueryAndNoMethodOverride(t *testing.T) {
	up := newGitBrokerUpstream(t, "gh-inst-token")
	p, _ := newGitBrokerProxy(t, map[string]uuid.UUID{"octocat/hello-world": uuid.New()}, upstreamAddr(up.srv))

	rec := httptest.NewRecorder()
	p.ServeHTTP(rec, mustLocalReq(t, http.MethodGet,
		"/wardyn/gh/octocat/hello-world.git/info/refs?service=git-upload-pack&ref=main&service=git-receive-pack", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("info/refs status = %d body=%q", rec.Code, rec.Body.String())
	}
	if up.gitQuery != "service=git-upload-pack" {
		t.Fatalf("forwarded query = %q, want only the checked service", up.gitQuery)
	}

	req := mustLocalReq(t, http.MethodPost,
		"/wardyn/gh/octocat/hello-world.git/git-upload-pack?x=1", strings.NewReader("0011command=fetch"))
	for _, h := range routeOverrideHeaders {
		req.Header.Set(h, http.MethodDelete)
	}
	rec = httptest.NewRecorder()
	p.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("git-upload-pack status = %d body=%q", rec.Code, rec.Body.String())
	}
	if up.gitQuery != "" {
		t.Fatalf("forwarded query = %q, want none on a pack POST", up.gitQuery)
	}
	for _, h := range routeOverrideHeaders {
		if v := up.gitHeaders.Values(h); len(v) != 0 {
			t.Errorf("github saw %s: %q, want it stripped", h, v)
		}
	}
}

// policyClosedPoll is the exact JSON the control plane's sandbox approval view gives for a credential approval the
// system cancelled for a changed policy: internal/api TestSandboxApprovalView_PolicyClosed pins the same bytes.
const (
	policyClosedID   = "5e2f0c9a-6b1d-4a83-9c47-0d1e2f3a4b5c"
	policyClosedPoll = `{"id":"` + policyClosedID + `","kind":"credential","state":"CANCELLED","policy_closed":true}`
)

// scriptedApprovalUpstream is a control plane whose mint and approval answers are scripted: each mint call and each
// poll of an approval id takes the next answer, and the last one repeats.
type scriptedApprovalUpstream struct {
	srv *httptest.Server

	mu        sync.Mutex
	mints     []scriptedMint
	polls     map[uuid.UUID][]string // poll bodies by approval id
	mintCalls int
	pollIDs   []uuid.UUID
}

type scriptedMint struct {
	status int
	body   string
}

func newScriptedApprovalUpstream(t *testing.T, mints []scriptedMint, polls map[uuid.UUID][]string) *scriptedApprovalUpstream {
	t.Helper()
	u := &scriptedApprovalUpstream{mints: mints, polls: polls}
	u.srv = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		u.mu.Lock()
		defer u.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/api/v1/internal/credentials/mint":
			m := u.mints[min(u.mintCalls, len(u.mints)-1)]
			u.mintCalls++
			w.WriteHeader(m.status)
			_, _ = io.WriteString(w, m.body)
		case strings.HasPrefix(r.URL.Path, "/api/v1/internal/approvals/"):
			id := uuid.MustParse(strings.TrimPrefix(r.URL.Path, "/api/v1/internal/approvals/"))
			n := 0
			for _, p := range u.pollIDs {
				if p == id {
					n++
				}
			}
			u.pollIDs = append(u.pollIDs, id)
			script := u.polls[id]
			_, _ = io.WriteString(w, script[min(n, len(script)-1)])
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(u.srv.Close)
	return u
}

func (u *scriptedApprovalUpstream) calls() (mints int, polls []uuid.UUID) {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.mintCalls, append([]uuid.UUID(nil), u.pollIDs...)
}

func pollBody(id uuid.UUID, state string) string {
	return `{"id":"` + id.String() + `","kind":"credential","state":"` + state + `"}`
}

func pendingConflict(id uuid.UUID) scriptedMint {
	return scriptedMint{http.StatusConflict, `{"code":"pending","approval_id":"` + id.String() + `"}`}
}

func tokenMint() scriptedMint {
	exp := time.Now().Add(time.Hour).UTC().Format(time.RFC3339)
	return scriptedMint{http.StatusOK, `{"kind":"git_pat","token":"pat-after-replacement","username":"u","expires_at":"` + exp + `"}`}
}

// waitScripted runs waitForGitApproval on approvalID against the scripted control plane, with a fast poll and the
// given approval budget.
func waitScripted(t *testing.T, up *scriptedApprovalUpstream, budget time.Duration, approvalID uuid.UUID) (token string, elapsed time.Duration, err error) {
	t.Helper()
	orig := gitApprovalPollInterval
	gitApprovalPollInterval = 5 * time.Millisecond
	t.Cleanup(func() { gitApprovalPollInterval = orig })
	t.Setenv(envGitApprovalTimeout, budget.String())
	p, _ := newGitBrokerProxy(t, map[string]uuid.UUID{"octocat/hello-world": uuid.New()}, upstreamAddr(up.srv))
	start := time.Now()
	token, _, _, err = p.waitForGitApproval(t.Context(), uuid.New(), approvalID)
	return token, time.Since(start), err
}

// TestGitApproval_FollowsReplacementAfterApproved: the approval is APPROVED, but the re-mint finds it ended for a
// changed policy and answers 409 with the replacement's id. The wait moves to the replacement and mints when it is
// approved.
func TestGitApproval_FollowsReplacementAfterApproved(t *testing.T) {
	first, second := uuid.New(), uuid.New()
	up := newScriptedApprovalUpstream(t,
		[]scriptedMint{pendingConflict(second), tokenMint()},
		map[uuid.UUID][]string{first: {pollBody(first, "APPROVED")}, second: {pollBody(second, "PENDING"), pollBody(second, "APPROVED")}})
	tok, _, err := waitScripted(t, up, 30*time.Second, first)
	mints, polls := up.calls()
	if err != nil || tok != "pat-after-replacement" {
		t.Fatalf("wait = %q, %v; want the token minted under the replacement", tok, err)
	}
	if mints != 2 || len(polls) != 3 || polls[0] != first || polls[1] != second || polls[2] != second {
		t.Fatalf("mints %d, polls %v; want 2 mints and polls first, second, second", mints, polls)
	}
}

// TestGitApproval_ReplacementStaysPendingEndsAtTheOriginalDeadline: following a replacement never restarts the
// clock. The replacement is followed just before the original deadline, and a replacement nobody decides ends the wait
// at that deadline: a reset would end it a whole budget later.
func TestGitApproval_ReplacementStaysPendingEndsAtTheOriginalDeadline(t *testing.T) {
	first, second := uuid.New(), uuid.New()
	const budget = 600 * time.Millisecond
	up := newScriptedApprovalUpstream(t,
		[]scriptedMint{pendingConflict(second)},
		map[uuid.UUID][]string{first: {pollBody(first, "PENDING")}, second: {pollBody(second, "PENDING")}})
	// The first approval turns APPROVED only at 80% of the budget, so the 409 and the follow come late.
	go func() {
		time.Sleep(budget * 8 / 10)
		up.mu.Lock()
		up.polls[first] = []string{pollBody(first, "APPROVED")}
		up.mu.Unlock()
	}()
	_, elapsed, err := waitScripted(t, up, budget, first)
	if err == nil || !strings.Contains(err.Error(), "timed out after") || !strings.Contains(err.Error(), second.String()) {
		t.Fatalf("wait = %v, want a timeout naming the replacement %s", err, second)
	}
	if _, polls := up.calls(); !slicesContains(polls, second) {
		t.Fatalf("polls %v never reached the replacement; the test did not follow it", polls)
	}
	if elapsed < budget-60*time.Millisecond || elapsed > budget+200*time.Millisecond {
		t.Fatalf("waited %s, want the original %s, not that plus a second budget", elapsed, budget)
	}
}

func slicesContains(ids []uuid.UUID, id uuid.UUID) bool {
	for _, x := range ids {
		if x == id {
			return true
		}
	}
	return false
}

// TestGitApproval_OtherConflictsKeepToday: a 409 that names the same approval, names none, is a denial, or is not
// the pending code keeps today's terminal error, even when it carries another id.
func TestGitApproval_OtherConflictsKeepToday(t *testing.T) {
	first, other := uuid.New(), uuid.New()
	for _, c := range []struct{ name, body string }{
		{"the same id", `{"code":"pending","approval_id":"` + first.String() + `"}`},
		{"no id", `{"code":"pending"}`},
		{"a denial with another id", `{"code":"denied","approval_id":"` + other.String() + `","denied":true,"reason":"no"}`},
		{"already minted", `{"code":"already_minted","error":"credential already minted (single-use)"}`},
		{"a body without the code", `{"approval_id":"` + other.String() + `"}`},
		{"pending and denied", `{"code":"pending","denied":true,"approval_id":"` + other.String() + `"}`},
		{"a generic id only", `{"code":"pending","id":"` + other.String() + `"}`},
		{"the zero id", `{"code":"pending","approval_id":"00000000-0000-0000-0000-000000000000"}`},
		{"an id that is not a uuid", `{"code":"pending","approval_id":"not-a-uuid"}`},
	} {
		t.Run(c.name, func(t *testing.T) {
			up := newScriptedApprovalUpstream(t, []scriptedMint{{http.StatusConflict, c.body}},
				map[uuid.UUID][]string{first: {pollBody(first, "APPROVED")}, other: {pollBody(other, "APPROVED")}})
			_, _, err := waitScripted(t, up, 30*time.Second, first)
			mints, polls := up.calls()
			if err == nil || !strings.Contains(err.Error(), "re-mint after approval status 409") {
				t.Fatalf("wait = %v, want today's re-mint error", err)
			}
			if mints != 1 || len(polls) != 1 {
				t.Fatalf("mints %d, polls %v; want 1 and 1: nothing is followed", mints, polls)
			}
		})
	}
}

// TestGitApproval_PolicyClosedCancelIsAskedAgain: a CANCELLED poll answer that carries policy_closed (the exact JSON
// the control plane's view pins) makes the broker ask for the credential again: a 200 is the token, and a 409 with a new
// id is followed. Every other CANCELLED answer keeps today's sentence and asks for nothing.
func TestGitApproval_PolicyClosedCancelIsAskedAgain(t *testing.T) {
	closedID := uuid.MustParse(policyClosedID)
	replacement := uuid.New()
	t.Run("a token", func(t *testing.T) {
		up := newScriptedApprovalUpstream(t, []scriptedMint{tokenMint()}, map[uuid.UUID][]string{closedID: {policyClosedPoll}})
		tok, _, err := waitScripted(t, up, 30*time.Second, closedID)
		if mints, _ := up.calls(); err != nil || tok != "pat-after-replacement" || mints != 1 {
			t.Fatalf("wait = %q, %v after %d mints; want the token from one re-mint", tok, err, mints)
		}
	})
	t.Run("the replacement is followed", func(t *testing.T) {
		up := newScriptedApprovalUpstream(t, []scriptedMint{pendingConflict(replacement), tokenMint()},
			map[uuid.UUID][]string{closedID: {policyClosedPoll}, replacement: {pollBody(replacement, "APPROVED")}})
		tok, _, err := waitScripted(t, up, 30*time.Second, closedID)
		mints, polls := up.calls()
		if err != nil || tok != "pat-after-replacement" || mints != 2 || len(polls) != 2 || polls[1] != replacement {
			t.Fatalf("wait = %q, %v; mints %d, polls %v; want the replacement polled and a token", tok, err, mints, polls)
		}
	})
	t.Run("another answer to the re-mint says the policy closed it", func(t *testing.T) {
		up := newScriptedApprovalUpstream(t, []scriptedMint{{http.StatusServiceUnavailable, `{"reason":"other"}`}},
			map[uuid.UUID][]string{closedID: {policyClosedPoll}})
		_, _, err := waitScripted(t, up, 30*time.Second, closedID)
		want := "credential approval " + closedID.String() + ` was closed because the policy changed; asking again answered 503: {"reason":"other"}`
		if err == nil || err.Error() != want {
			t.Fatalf("wait = %v, want %q", err, want)
		}
	})
	t.Run("a re-mint whose answer cannot be read says the policy closed it", func(t *testing.T) {
		up := newScriptedApprovalUpstream(t, []scriptedMint{{http.StatusOK, `not json`}},
			map[uuid.UUID][]string{closedID: {policyClosedPoll}})
		_, _, err := waitScripted(t, up, 30*time.Second, closedID)
		want := "credential approval " + closedID.String() + " was closed because the policy changed; asking again failed: decode mint response"
		if err == nil || !strings.HasPrefix(err.Error(), want) {
			t.Fatalf("wait = %v, want it to start %q", err, want)
		}
	})
	for name, body := range map[string]string{
		"a run-end cancel":                         `{"id":"` + closedID.String() + `","kind":"credential","state":"CANCELLED"}`,
		"the flag on a state that is not a cancel": `{"id":"` + closedID.String() + `","kind":"credential","state":"DENIED","policy_closed":true}`,
	} {
		t.Run(name, func(t *testing.T) {
			up := newScriptedApprovalUpstream(t, []scriptedMint{tokenMint()}, map[uuid.UUID][]string{closedID: {body}})
			_, _, err := waitScripted(t, up, 30*time.Second, closedID)
			mints, _ := up.calls()
			if err == nil || mints != 0 {
				t.Fatalf("wait = %v after %d mints; want a terminal error and no mint", err, mints)
			}
			if strings.Contains(body, "CANCELLED") && !strings.Contains(err.Error(), "the run ended before anyone decided it") {
				t.Fatalf("wait = %v, want today's CANCELLED sentence", err)
			}
		})
	}
}
