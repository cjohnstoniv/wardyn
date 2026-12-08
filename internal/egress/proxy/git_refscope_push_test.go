// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package proxy

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/ghscope"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

const pushServiceLine = "# service=git-receive-pack\n"

func (h *refScopeHarness) receiveAdvert(proto string) *httptest.ResponseRecorder {
	req := mustLocalReq(h.t, http.MethodGet, "/wardyn/gh/Octocat/Hello-World.git/info/refs?service=git-receive-pack", nil)
	if proto != "" {
		req.Header.Set("Git-Protocol", proto)
	}
	rec := httptest.NewRecorder()
	h.p.ServeHTTP(rec, req)
	return rec
}

func (h *refScopeHarness) receivePost() *httptest.ResponseRecorder {
	req := mustLocalReq(h.t, http.MethodPost, "/wardyn/gh/Octocat/Hello-World.git/git-receive-pack", strings.NewReader("0000"))
	rec := httptest.NewRecorder()
	h.p.ServeHTTP(rec, req)
	return rec
}

// rows is every decision row written, as "decision rule_source".
func (h *refScopeHarness) rows() []string { return decisionRows(h.t, h.buf) }

func countRow(rows []string, want string) int {
	n := 0
	for _, r := range rows {
		if r == want {
			n++
		}
	}
	return n
}

const pushCaps = "report-status delete-refs ofs-delta agent=git/github"

// pushAdvert is a receive-pack advertisement: the service line, then the ref lines (the first with the capabilities).
func pushAdvert(refs ...string) string {
	var b strings.Builder
	b.WriteString(pkt(pushServiceLine) + "0000")
	for i, l := range refs {
		if i == 0 {
			l += "\x00" + pushCaps
		}
		b.WriteString(pkt(l + "\n"))
	}
	b.WriteString("0000")
	return b.String()
}

func TestRefScopeReceiveAdvertFiltered(t *testing.T) {
	h := newRefScopeHarness(t, scopeMainRelease, nil)
	own := "refs/heads/wardyn/" + h.p.runID.String() + "/a"
	h.forge.answer = func(forgeReq) (int, string) {
		return http.StatusOK, pushAdvert(
			tipMain+" refs/heads/main",
			tipSecret+" refs/heads/secret",
			tipSecret+" refs/heads/secret^{}",
			tipOther+" "+own,
			tipOther+" refs/heads/wardyn/"+uuid.NewString()+"/b",
			tipTagObj+" refs/tags/v1",
			tipTagPeel+" refs/tags/v1^{}",
			tipSecret+" refs/tags/v2",
			tipSecret+" refs/tags/v2^{}",
			tipSecret+" .have",
		)
	}
	rec := h.receiveAdvert("version=2")
	want := pkt(pushServiceLine) + "0000" + pkt(tipMain+" refs/heads/main\x00"+pushCaps+"\n") + pkt(tipOther+" "+own+"\n") +
		pkt(tipTagObj+" refs/tags/v1\n") + pkt(tipTagPeel+" refs/tags/v1^{}\n") + "0000"
	if rec.Code != http.StatusOK || rec.Body.String() != want {
		t.Fatalf("advert = %d\n%q\nwant\n%q", rec.Code, rec.Body.String(), want)
	}
	if got := rec.Header().Get("Content-Length"); got != "" {
		t.Errorf("Content-Length = %q, want none", got)
	}
	reqs := h.forge.seen()
	if len(reqs) != 1 || reqs[0].header.Get("Git-Protocol") != "" || reqs[0].header.Get("Accept-Encoding") != "identity" {
		t.Errorf("forge request = %+v, want no Git-Protocol and an identity answer", reqs)
	}
}

func TestRefScopeReceiveAdvertNoneKept(t *testing.T) {
	h := newRefScopeHarness(t, scopeMainRelease, func(forgeReq) (int, string) {
		return http.StatusOK, pushAdvert(tipSecret+" refs/heads/secret", tipSecret+" .have")
	})
	rec := h.receiveAdvert("")
	want := pkt(pushServiceLine) + "0000" + pkt(zeroOID+" capabilities^{}\x00"+pushCaps+"\n") + "0000"
	if rec.Code != http.StatusOK || rec.Body.String() != want {
		t.Fatalf("advert = %d\n%q\nwant\n%q", rec.Code, rec.Body.String(), want)
	}
	// An empty repository's own capabilities line is kept the same way.
	h.forge.answer = func(forgeReq) (int, string) { return http.StatusOK, pushAdvert(zeroOID + " capabilities^{}") }
	if rec := h.receiveAdvert(""); rec.Body.String() != want {
		t.Errorf("empty repository advert = %q, want %q", rec.Body.String(), want)
	}
}

func TestRefScopeReceiveAdvertAddsNoThin(t *testing.T) {
	spec := types.RunPolicySpec{PushRules: &types.PushRulesSpec{DenyPaths: []string{".github/workflows/**"}}}
	h := newRefScopeHarnessSpec(t, scopeMainRelease, spec, func(forgeReq) (int, string) {
		return http.StatusOK, pushAdvert(tipSecret+" refs/heads/secret", tipMain+" refs/heads/main")
	})
	rec := h.receiveAdvert("")
	want := pkt(pushServiceLine) + "0000" + pkt(tipMain+" refs/heads/main\x00"+pushCaps+" no-thin\n") + "0000"
	if rec.Code != http.StatusOK || rec.Body.String() != want || strings.Count(rec.Body.String(), "no-thin") != 1 {
		t.Fatalf("advert = %d %q, want %q", rec.Code, rec.Body.String(), want)
	}
	h.forge.answer = func(forgeReq) (int, string) { return http.StatusOK, pushAdvert(tipSecret + " refs/heads/secret") }
	want = pkt(pushServiceLine) + "0000" + pkt(zeroOID+" capabilities^{}\x00"+pushCaps+" no-thin\n") + "0000"
	if rec := h.receiveAdvert(""); rec.Body.String() != want {
		t.Errorf("none kept = %q, want %q", rec.Body.String(), want)
	}
}

func TestRefScopeReceiveAdvertUnknownLine(t *testing.T) {
	for name, advert := range map[string]string{
		"not a ref":      pushAdvert(tipMain+" refs/heads/main", tipSecret+" HEAD"),
		"no oid":         pushAdvert(tipMain+" refs/heads/main", "refs/heads/secret"),
		"nul in a ref":   pushAdvert(tipMain+" refs/heads/main", tipSecret+" refs/heads/x\x00y"),
		"no capability":  pkt(pushServiceLine) + "0000" + pkt(tipMain+" refs/heads/main\n") + "0000",
		"ends early":     pkt(pushServiceLine) + "0000" + pkt(tipMain+" refs/heads/main\x00"+pushCaps+"\n"),
		"extra after v0": pushAdvert(zeroOID+" capabilities^{}", tipSecret+" refs/heads/secret"),
	} {
		t.Run(name, func(t *testing.T) {
			h := newRefScopeHarness(t, scopeMainRelease, func(forgeReq) (int, string) { return http.StatusOK, advert })
			rec := h.receiveAdvert("")
			if rec.Code != http.StatusBadGateway || strings.Contains(rec.Body.String(), tipMain) {
				t.Fatalf("advert = %d %q, want a 502 with no ref list", rec.Code, rec.Body.String())
			}
			if h.refScopeRows() != 1 {
				t.Errorf("ref-scope rows = %d, want 1", h.refScopeRows())
			}
		})
	}
}

func TestRefScopeReceiveAdvertForgeErrorRelayed(t *testing.T) {
	h := newRefScopeHarness(t, scopeMainRelease, func(forgeReq) (int, string) { return http.StatusNotFound, "no such repository" })
	if rec := h.receiveAdvert(""); rec.Code != http.StatusNotFound || rec.Body.String() != "no such repository" {
		t.Errorf("advert = %d %q, want the forge's own 404", rec.Code, rec.Body.String())
	}
}

func TestRefScopePushRefusedUnconfined(t *testing.T) {
	forgeAnswer := func(forgeReq) (int, string) { return http.StatusOK, pushAdvert(tipMain + " refs/heads/main") }
	check := func(t *testing.T, h *refScopeHarness) {
		t.Helper()
		for name, rec := range map[string]*httptest.ResponseRecorder{"advert": h.receiveAdvert(""), "post": h.receivePost()} {
			if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(),
				"octocat/hello-world is ref-scoped, and this run's pushes are not confined to its own branches, so pushing to it is refused") {
				t.Errorf("%s = %d %q", name, rec.Code, rec.Body.String())
			}
		}
		if n := countRow(h.rows(), "deny "+ruleSourceGitRefScope); n != 2 {
			t.Errorf("ref-scope deny rows = %d, want 2 (rows %q)", n, h.rows())
		}
		if h.forge.mintCount() != 0 || len(h.forge.seen()) != 0 {
			t.Errorf("a refused push reached the mint or the forge: mints=%d reqs=%d", h.forge.mintCount(), len(h.forge.seen()))
		}
	}
	t.Run("git_push_any_branch", func(t *testing.T) {
		t.Setenv(envEnforceBranchNS, "")
		check(t, newRefScopeHarnessSpec(t, scopeMainRelease, types.RunPolicySpec{GitPushAnyBranch: true}, forgeAnswer))
	})
	t.Run("operator switch off", func(t *testing.T) {
		t.Setenv(envEnforceBranchNS, "off")
		check(t, newRefScopeHarness(t, scopeMainRelease, forgeAnswer))
	})
	t.Run("confined push goes on", func(t *testing.T) {
		t.Setenv(envEnforceBranchNS, "")
		h := newRefScopeHarness(t, scopeMainRelease, forgeAnswer)
		if rec := h.receiveAdvert(""); rec.Code != http.StatusOK {
			t.Errorf("confined advert = %d %q, want 200", rec.Code, rec.Body.String())
		}
	})
}

// forgeFor answers an ls-refs POST with listing and every other request with answer.
func forgeFor(listing string, answer func(forgeReq) (int, string)) func(forgeReq) (int, string) {
	return func(r forgeReq) (int, string) {
		if r.method == http.MethodPost && bytes.Contains(r.body, []byte("command=ls-refs")) {
			return http.StatusOK, listing
		}
		return answer(r)
	}
}

func TestRefScopeRereadOnTipMiss(t *testing.T) {
	listing := lsRefsLines(tipMain+" HEAD symref-target:refs/heads/main", tipMain+" refs/heads/main", tipSecret+" refs/heads/secret")
	h := newRefScopeHarness(t, scopeMainRelease, forgeFor(listing, func(forgeReq) (int, string) { return http.StatusOK, "PACK-DATA" }))
	body := fetchBody("thin-pack", "want "+tipMain, "done")
	rec := h.post(body, "version=2", nil)
	if rec.Code != http.StatusOK || rec.Body.String() != "PACK-DATA" {
		t.Fatalf("fetch = %d %q", rec.Code, rec.Body.String())
	}
	reqs := h.forge.seen()
	if len(reqs) != 2 {
		t.Fatalf("forge saw %d requests, want the re-read then the fetch", len(reqs))
	}
	re := reqs[0]
	if re.method != http.MethodPost || re.header.Get("Git-Protocol") != "version=2" || re.header.Get("Accept-Encoding") != "identity" {
		t.Errorf("re-read request = %+v", re)
	}
	wantBody := pkt("command=ls-refs\n") + "0001" + pkt("peel\n") + pkt("symrefs\n") + pkt("ref-prefix refs/heads/main\n") +
		pkt("ref-prefix refs/heads/release/\n") + pkt("ref-prefix refs/tags/v1\n") + "0000"
	if string(re.body) != wantBody {
		t.Errorf("re-read body = %q, want %q", re.body, wantBody)
	}
	if string(reqs[1].body) != body {
		t.Errorf("fetch body = %q, want %q", reqs[1].body, body)
	}
	rows := h.rows()
	if countRow(rows, "allow "+ruleSourceGitRefScopeRead) != 1 || countRow(rows, "deny "+ruleSourceGitRefScope) != 0 {
		t.Errorf("rows = %q, want one ref-scope-read allow and no deny", rows)
	}
	if h.p.refTips.has(refScopeRepo, tipSecret) {
		t.Error("a forbidden ref's tip was remembered by the re-read")
	}
	// The tip is cached now: the next fetch does not re-read.
	if rec := h.post(body, "version=2", nil); rec.Code != http.StatusOK || len(h.forge.seen()) != 3 {
		t.Errorf("second fetch = %d with %d forge requests, want 200 and no second re-read", rec.Code, len(h.forge.seen()))
	}
}

func TestRefScopeRereadStillMissRefused(t *testing.T) {
	h := newRefScopeHarness(t, scopeMainRelease, forgeFor(lsRefsLines(tipMain+" refs/heads/main"),
		func(forgeReq) (int, string) { return http.StatusOK, "PACK-DATA" }))
	rec := h.post(fetchBody("want "+tipSecret, "done"), "version=2", nil)
	if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), "not the tip of a branch or tag") {
		t.Fatalf("fetch = %d %q", rec.Code, rec.Body.String())
	}
	for _, r := range h.forge.seen() {
		if !bytes.Contains(r.body, []byte("command=ls-refs")) {
			t.Errorf("the refused fetch was forwarded: %q", r.body)
		}
	}
	if h.refScopeRows() != 1 {
		t.Errorf("ref-scope rows = %d, want 1", h.refScopeRows())
	}
}

func TestRefScopeRereadFailureRefused(t *testing.T) {
	for name, answer := range map[string]func(forgeReq) (int, string){
		"500":       func(forgeReq) (int, string) { return http.StatusInternalServerError, "boom" },
		"truncated": func(forgeReq) (int, string) { return http.StatusOK, pkt(tipMain + " refs/heads/main\n") },
		"malformed": func(forgeReq) (int, string) { return http.StatusOK, "zzzz" },
	} {
		t.Run(name, func(t *testing.T) {
			h := newRefScopeHarness(t, scopeMainRelease, answer)
			rec := h.post(fetchBody("want "+tipMain, "done"), "version=2", nil)
			if rec.Code != http.StatusBadGateway || !strings.Contains(rec.Body.String(),
				"wardyn: could not read octocat/hello-world's branches and tags to check this fetch") {
				t.Fatalf("fetch = %d %q", rec.Code, rec.Body.String())
			}
			if len(h.forge.seen()) != 1 {
				t.Errorf("forge saw %d requests, want only the re-read", len(h.forge.seen()))
			}
			if h.refScopeRows() != 1 || countRow(h.rows(), "allow "+ruleSourceGitRefScopeRead) != 0 {
				t.Errorf("rows = %q, want one ref-scope deny and no re-read allow", h.rows())
			}
		})
	}
}

// ghRefScopeProxy is a proxy whose GitHub CLI door grants every capability these tests use over two repositories,
// one of them ref-scoped.
func ghRefScopeProxy(t *testing.T, scoped map[string][]string, up *ghUpstream) (*Proxy, *bytes.Buffer) {
	t.Helper()
	g := &GitHubAPIGrant{
		Capabilities: []ghscope.Capability{ghscope.CapCodeRead, ghscope.CapIssuesRead, ghscope.CapActionsRead, ghscope.CapPackagesRead},
		Repos:        []string{"acme/app", "acme/open"},
		Grants:       map[string]uuid.UUID{"acme": uuid.New()},
	}
	buf := &bytes.Buffer{}
	return newProxy(Options{
		RunID:           uuid.New(),
		Policy:          CompilePolicy(types.RunPolicySpec{AllowedDomains: []string{"api.github.com:443"}}),
		Sink:            &decisionSink{out: buf, ch: make(chan queuedDecision, 64)},
		Resolver:        publicResolver{},
		Dial:            redirectDial(upstreamAddr(up.srv)),
		ControlPlaneURL: "https://wardynd.test:8080",
		RunToken:        newTokenSource("RUNTOK"),
		TLSClientConfig: testInsecureTLSConfig,
		ControlTLS:      testInsecureTLSConfig,
		GitHubAPI:       g,
		GitReadRefs:     scoped,
	}), buf
}

func ghDoor(t *testing.T, p *Proxy, target string) *httptest.ResponseRecorder {
	t.Helper()
	rec := httptest.NewRecorder()
	p.serveMITMRequest(rec, ghTunnelRequest(t, http.MethodGet, target), ghscope.APIHost, 443)
	return rec
}

func TestGitHubAPIRefusesCodeReadOnRefScopedRepo(t *testing.T) {
	up := newGHUpstream(t)
	p, buf := ghRefScopeProxy(t, map[string][]string{"acme/app": {"refs/heads/main"}}, up)
	for _, target := range []string{
		"/repos/acme/app/contents/README.md",
		"/repos/Acme/App/pulls/1",
		"/repos/acme/app/pulls/1/files",
		"/repos/acme/app/actions/runs",
		"/repos/acme/app/actions/runs/1/logs",
		"/repos/acme/app/commits",
	} {
		rec := ghDoor(t, p, target)
		ghRefused(t, rec)
		if !strings.Contains(rec.Body.String(), "acme/app is ref-scoped for this run: its files, commits, pull request contents and Actions are not available through the GitHub CLI") {
			t.Errorf("%s refusal = %s", target, rec.Body)
		}
	}
	if mints, seen := up.counts(); mints != 0 || len(seen) != 0 {
		t.Fatalf("a refused request reached the mint or upstream: mints %d seen %q", mints, seen)
	}
	for _, target := range []string{"/repos/acme/app/issues", "/repos/acme/open/contents/README.md"} {
		if rec := ghDoor(t, p, target); rec.Code != http.StatusOK {
			t.Errorf("%s = %d %s, want it to pass", target, rec.Code, rec.Body)
		}
	}
	if n := countRow(decisionRows(t, buf), "deny "+ruleSourceGitHubAPIRefused); n != 6 {
		t.Errorf("refused rows = %d, want 6", n)
	}
}

func TestRefScopedRunRefusesPackagesRead(t *testing.T) {
	packages := []string{"/orgs/acme/packages?package_type=container", "/users/acme/packages?package_type=container"}
	up := newGHUpstream(t)
	p, _ := ghRefScopeProxy(t, map[string][]string{"acme/app": {"refs/heads/main"}}, up)
	for _, target := range packages {
		rec := ghDoor(t, p, target)
		ghRefused(t, rec)
		if !strings.Contains(rec.Body.String(), "packages are not available through the GitHub CLI") {
			t.Errorf("%s refusal = %s", target, rec.Body)
		}
	}
	if mints, seen := up.counts(); mints != 0 || len(seen) != 0 {
		t.Fatalf("a refused request reached the mint or upstream: mints %d seen %q", mints, seen)
	}
	// The same grant with no ref-scoped repository reads packages as before.
	up = newGHUpstream(t)
	p, _ = ghRefScopeProxy(t, nil, up)
	for _, target := range packages {
		if rec := ghDoor(t, p, target); rec.Code != http.StatusOK {
			t.Errorf("%s = %d %s, want it to pass with nothing ref-scoped", target, rec.Code, rec.Body)
		}
	}
}

func TestRefScopedAPIRefusalNamesNoRepo(t *testing.T) {
	up := newGHUpstream(t)
	p, _ := ghRefScopeProxy(t, map[string][]string{"acme/app": {}}, up)
	if why := p.refScopedAPIRefusal(ghscope.Verdict{Capability: ghscope.CapActionsRead, Owner: "acme"}); why == "" {
		t.Error("an Actions route that names no repository passed on a run with a ref-scoped repository")
	}
	if why := p.refScopedAPIRefusal(ghscope.Verdict{Capability: ghscope.CapIssuesRead, Repo: "acme/app"}); why != "" {
		t.Errorf("an issues read was refused: %q", why)
	}
	p, _ = ghRefScopeProxy(t, nil, up)
	if why := p.refScopedAPIRefusal(ghscope.Verdict{Capability: ghscope.CapCodeRead, Repo: "acme/app"}); why != "" {
		t.Errorf("a run with nothing ref-scoped was refused: %q", why)
	}
}

// A `version 1` line after the service line is passed on as itself, not replaced by the flush read before it.
func TestRefScopeReceiveAdvertKeepsVersionLine(t *testing.T) {
	src := pkt(pushServiceLine) + "0000" + pkt("version 1\n") + pkt(tipMain+" refs/heads/main\x00"+pushCaps+"\n") + "0000"
	var out bytes.Buffer
	ok := filterReceiveAdvert(strings.NewReader(src), func(b []byte) { out.Write(b) }, []string{"refs/heads/main"}, "refs/heads/wardyn/x/", false)
	want := pkt(pushServiceLine) + "0000" + pkt("version 1\n") + pkt(tipMain+" refs/heads/main\x00"+pushCaps+"\n") + "0000"
	if !ok || out.String() != want {
		t.Fatalf("filterReceiveAdvert = %v\n%q\nwant\n%q", ok, out.String(), want)
	}
}

// eofProbe records whether its reader was read to the end.
type eofProbe struct {
	io.Reader
	eof bool
}

func (e *eofProbe) Read(b []byte) (int, error) {
	n, err := e.Reader.Read(b)
	if err == io.EOF {
		e.eof = true
	}
	return n, err
}

func (e *eofProbe) Close() error { return nil }

// An upstream that sends its answer and its flush and then keeps the stream open does not hold the client: the answer
// is written whole and the handler returns once the bounded read-on ends.
func TestRefScopeAnswerDoesNotWaitOnAnOpenUpstream(t *testing.T) {
	h := newRefScopeHarness(t, scopeMainRelease, nil)
	open := func(s string) *http.Response {
		pr, pw := io.Pipe()
		go func() { _, _ = pw.Write([]byte(s)) }() // the answer and its flush; the stream is never closed
		t.Cleanup(func() { _ = pr.Close() })
		return &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: pr}
	}
	for name, relay := range map[string]func(w http.ResponseWriter){
		"ls-refs": func(w http.ResponseWriter) {
			h.p.relayLsRefs(w, open(lsRefsLines(tipMain+" refs/heads/main")), refScopeRepo)
		},
		"push advert": func(w http.ResponseWriter) {
			h.p.relayReceiveAdvert(w, open(pushAdvert(tipMain+" refs/heads/main")), &refScopeReq{kind: refScopeReceiveAdvert, r: mustLocalReq(t, http.MethodGet, "/", nil)}, refScopeRepo)
		},
	} {
		t.Run(name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			done := make(chan struct{})
			start := time.Now()
			go func() {
				relay(rec)
				close(done)
			}()
			select {
			case <-done:
			case <-time.After(5 * time.Second):
				t.Fatal("the client's answer waited on an upstream that never closed its stream")
			}
			if took := time.Since(start); took > 3*time.Second {
				t.Errorf("the answer took %v, want it to end once the bounded read-on does", took)
			}
			if rec.Code != http.StatusOK || rec.Body.Len() == 0 {
				t.Errorf("answer = %d with %d bytes, want the filtered answer written whole", rec.Code, rec.Body.Len())
			}
		})
	}
}

// A filtered answer that ends with its flush is read on to the end of the body, so a byte count that waits for the
// end sees a complete answer even when the body reports its end on a read of its own.
func TestRefScopeFilteredAnswerReadsToEnd(t *testing.T) {
	h := newRefScopeHarness(t, scopeMainRelease, nil)
	answer := func(s string) (*eofProbe, *http.Response) {
		probe := &eofProbe{Reader: bytes.NewReader([]byte(s))}
		return probe, &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: probe}
	}
	probe, resp := answer(lsRefsLines(tipMain + " refs/heads/main"))
	h.p.relayLsRefs(httptest.NewRecorder(), resp, refScopeRepo)
	if !probe.eof {
		t.Error("ls-refs: the answer was not read to its end")
	}
	probe, resp = answer(pushAdvert(tipMain + " refs/heads/main"))
	h.p.relayReceiveAdvert(httptest.NewRecorder(), resp, &refScopeReq{kind: refScopeReceiveAdvert, r: mustLocalReq(t, http.MethodGet, "/", nil)}, refScopeRepo)
	if !probe.eof {
		t.Error("push advert: the answer was not read to its end")
	}
}
