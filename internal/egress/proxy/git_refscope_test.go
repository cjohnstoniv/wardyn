// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package proxy

import (
	"bytes"
	"compress/gzip"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/types"
)

const refScopeRepo = "octocat/hello-world"

var (
	tipMain    = strings.Repeat("a", 40)
	tipRelease = strings.Repeat("b", 40)
	tipSecret  = strings.Repeat("c", 40)
	tipOther   = strings.Repeat("d", 40)
	tipTagObj  = strings.Repeat("e", 40)
	tipTagPeel = strings.Repeat("f", 40)
	tipParent  = strings.Repeat("9", 40)
)

// forgeReq is one request the fake forge received.
type forgeReq struct {
	method, query string
	header        http.Header
	body          []byte
}

// refScopeForge is one TLS server standing in for the control-plane mint route and the forge. A request that is
// not the mint is recorded and answered by answer.
type refScopeForge struct {
	srv    *httptest.Server
	mu     sync.Mutex
	mints  int
	reqs   []forgeReq
	answer func(r forgeReq) (status int, body string)
	held   chan struct{} // non-nil: after its answer the forge keeps the stream open until the client closes it
}

// holdOpen makes the forge keep each answer's stream open after the answer, as a forge that never ends it would.
func (f *refScopeForge) holdOpen(t *testing.T) {
	f.mu.Lock()
	f.held = make(chan struct{})
	f.mu.Unlock()
	t.Cleanup(func() { close(f.held) })
}

func newRefScopeForge(t *testing.T, answer func(r forgeReq) (int, string)) *refScopeForge {
	t.Helper()
	f := &refScopeForge{answer: answer}
	exp := time.Now().Add(time.Hour).UTC().Format(time.RFC3339)
	f.srv = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/internal/credentials/mint" {
			f.mu.Lock()
			f.mints++
			f.mu.Unlock()
			_, _ = io.WriteString(w, `{"kind":"github_token","token":"gh-inst-token","jti":"j","expires_at":"`+exp+`"}`)
			return
		}
		body, _ := io.ReadAll(r.Body)
		fr := forgeReq{method: r.Method, query: r.URL.RawQuery, header: r.Header.Clone(), body: body}
		f.mu.Lock()
		f.reqs = append(f.reqs, fr)
		held := f.held
		f.mu.Unlock()
		status, out := f.answer(fr)
		w.WriteHeader(status)
		_, _ = io.WriteString(w, out)
		if held != nil {
			_ = http.NewResponseController(w).Flush()
			select {
			case <-r.Context().Done():
			case <-held:
			}
		}
	}))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *refScopeForge) seen() []forgeReq {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.reqs)
}

func (f *refScopeForge) mintCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.mints
}

type refScopeHarness struct {
	t     *testing.T
	forge *refScopeForge
	p     *Proxy
	buf   *bytes.Buffer
}

// newRefScopeHarness builds a proxy granted refScopeRepo with the given ref scoping (nil: not ref-scoped).
func newRefScopeHarness(t *testing.T, scoped map[string][]string, answer func(r forgeReq) (int, string)) *refScopeHarness {
	t.Helper()
	return newRefScopeHarnessSpec(t, scoped, types.RunPolicySpec{}, answer)
}

// newRefScopeHarnessSpec is newRefScopeHarness for a run with the given policy.
func newRefScopeHarnessSpec(t *testing.T, scoped map[string][]string, spec types.RunPolicySpec, answer func(r forgeReq) (int, string)) *refScopeHarness {
	t.Helper()
	forge := newRefScopeForge(t, answer)
	buf := &bytes.Buffer{}
	p := newProxy(Options{
		RunID:           uuid.New(),
		Policy:          CompilePolicy(spec),
		Sink:            &decisionSink{out: buf, ch: make(chan queuedDecision, 64)},
		Resolver:        publicResolver{},
		Dial:            redirectDial(upstreamAddr(forge.srv)),
		ControlPlaneURL: "https://wardynd.test:8080",
		RunToken:        newTokenSource("RUNTOK"),
		TLSClientConfig: testInsecureTLSConfig,
		ControlTLS:      testInsecureTLSConfig,
		GitGrants:       map[string]uuid.UUID{refScopeRepo: uuid.New()},
		GitReadRefs:     scoped,
	})
	return &refScopeHarness{t: t, forge: forge, p: p, buf: buf}
}

func (h *refScopeHarness) advert(proto string) *httptest.ResponseRecorder {
	req := mustLocalReq(h.t, http.MethodGet, "/wardyn/gh/Octocat/Hello-World.git/info/refs?service=git-upload-pack", nil)
	if proto != "" {
		req.Header.Set("Git-Protocol", proto)
	}
	rec := httptest.NewRecorder()
	h.p.ServeHTTP(rec, req)
	return rec
}

func (h *refScopeHarness) post(body, proto string, hdr map[string]string) *httptest.ResponseRecorder {
	req := mustLocalReq(h.t, http.MethodPost, "/wardyn/gh/Octocat/Hello-World.git/git-upload-pack", strings.NewReader(body))
	if proto != "" {
		req.Header.Set("Git-Protocol", proto)
	}
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	h.p.ServeHTTP(rec, req)
	return rec
}

// refScopeRows is the count of deny rows this gate wrote.
func (h *refScopeHarness) refScopeRows() int {
	n := 0
	for _, r := range decisionRows(h.t, h.buf) {
		if r == "deny "+ruleSourceGitRefScope {
			n++
		}
	}
	return n
}

// v2Request builds one v2 command request.
func v2Request(cmd string, caps, args []string) string {
	var b strings.Builder
	b.WriteString(pkt("command=" + cmd + "\n"))
	for _, c := range caps {
		b.WriteString(pkt(c + "\n"))
	}
	b.WriteString("0001")
	for _, a := range args {
		b.WriteString(pkt(a + "\n"))
	}
	b.WriteString("0000")
	return b.String()
}

var v2Caps = []string{"agent=git/2.43.0", "object-format=sha1"}

func lsRefsLines(lines ...string) string {
	var b strings.Builder
	for _, l := range lines {
		b.WriteString(pkt(l + "\n"))
	}
	b.WriteString("0000")
	return b.String()
}

// listingForge answers every POST with the ls-refs answer and records it.
func listingAnswer(answer string) func(forgeReq) (int, string) {
	return func(r forgeReq) (int, string) {
		if r.method == http.MethodGet {
			return http.StatusOK, pkt("version 2\n") + pkt("agent=git/github\n") + pkt("object-format=sha1\n") +
				pkt("ls-refs=unborn\n") + pkt("fetch=shallow wait-for-done\n") + "0000"
		}
		return http.StatusOK, answer
	}
}

var scopeMainRelease = map[string][]string{refScopeRepo: {"refs/heads/main", "refs/heads/release/*", "refs/tags/v1"}}

func TestRefScopeUnscopedRepoUnchanged(t *testing.T) {
	h := newRefScopeHarness(t, nil, func(forgeReq) (int, string) { return http.StatusOK, "git-pack-data" })
	rec := h.advert("")
	if rec.Code != http.StatusOK || rec.Body.String() != "git-pack-data" {
		t.Fatalf("advert = %d %q", rec.Code, rec.Body.String())
	}
	body := "0011command=fetch0001not-parsed"
	rec = h.post(body, "", map[string]string{"Content-Encoding": "gzip"})
	if rec.Code != http.StatusOK || rec.Body.String() != "git-pack-data" {
		t.Fatalf("post = %d %q", rec.Code, rec.Body.String())
	}
	reqs := h.forge.seen()
	if len(reqs) != 2 {
		t.Fatalf("forge saw %d requests, want 2", len(reqs))
	}
	if string(reqs[1].body) != body {
		t.Errorf("forge body = %q, want the body as sent", reqs[1].body)
	}
	if got := reqs[1].header.Get("Content-Encoding"); got != "gzip" {
		t.Errorf("Content-Encoding = %q, want gzip kept", got)
	}
	if got := reqs[0].header.Get("Git-Protocol"); got != "" {
		t.Errorf("Git-Protocol = %q, want none added", got)
	}
	if h.refScopeRows() != 0 {
		t.Error("an unscoped repository wrote a ref-scope row")
	}
}

func TestRefScopeNeedsProtocolV2(t *testing.T) {
	h := newRefScopeHarness(t, scopeMainRelease, listingAnswer(lsRefsLines()))
	for _, proto := range []string{"", "version=1", "version=22", "object-format=sha1"} {
		if rec := h.advert(proto); rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), "protocol version 2") {
			t.Errorf("advert %q = %d %q", proto, rec.Code, rec.Body.String())
		}
		if rec := h.post(v2Request("ls-refs", v2Caps, nil), proto, nil); rec.Code != http.StatusForbidden {
			t.Errorf("post %q = %d", proto, rec.Code)
		}
	}
	if n := h.refScopeRows(); n != 8 {
		t.Errorf("ref-scope rows = %d, want 8", n)
	}
	if h.forge.mintCount() != 0 || len(h.forge.seen()) != 0 {
		t.Errorf("a refusal reached the mint or the forge: mints=%d reqs=%d", h.forge.mintCount(), len(h.forge.seen()))
	}
	if rec := h.advert("version=2:object-format=sha1"); rec.Code != http.StatusOK {
		t.Errorf("a version=2 element among others = %d, want 200", rec.Code)
	}
}

func TestRefScopeAdvertKeepsSafeCapabilities(t *testing.T) {
	h := newRefScopeHarness(t, scopeMainRelease, func(forgeReq) (int, string) {
		return http.StatusOK, pkt("# service=git-upload-pack\n") + "0000" + pkt("version 2\n") + pkt("agent=git/github-x\n") +
			pkt("ls-refs=unborn\n") + pkt("fetch=shallow wait-for-done filter packfile-uris ref-in-want sideband-all\n") +
			pkt("server-option\n") + pkt("object-format=sha1\n") + pkt("object-info\n") + pkt("bundle-uri\n") +
			pkt("session-id=abc\n") + pkt("unknown-thing=1\n") + "0000"
	})
	rec := h.advert("version=2")
	want := pkt("# service=git-upload-pack\n") + "0000" + pkt("version 2\n") + pkt("agent=git/github-x\n") +
		pkt("ls-refs=unborn\n") + pkt("fetch=shallow wait-for-done sideband-all\n") + pkt("object-format=sha1\n") + "0000"
	if rec.Code != http.StatusOK || rec.Body.String() != want {
		t.Fatalf("advert = %d %q, want %q", rec.Code, rec.Body.String(), want)
	}
	if got := rec.Header().Get("Content-Length"); got != "" && got != strconv.Itoa(len(want)) {
		t.Errorf("Content-Length = %q, want %d", got, len(want))
	}
	if reqs := h.forge.seen(); len(reqs) != 1 || reqs[0].header.Get("Git-Protocol") != "version=2" ||
		reqs[0].header.Get("Accept-Encoding") != "identity" {
		t.Errorf("forge request = %+v", reqs)
	}
}

func TestRefScopeAdvertRefusesV0Answer(t *testing.T) {
	h := newRefScopeHarness(t, scopeMainRelease, func(forgeReq) (int, string) {
		return http.StatusOK, pkt("# service=git-upload-pack\n") + "0000" + pkt(tipMain+" HEAD\x00multi_ack\n") + pkt(tipSecret+" refs/heads/secret\n") + "0000"
	})
	rec := h.advert("version=2")
	if rec.Code != http.StatusBadGateway || strings.Contains(rec.Body.String(), tipSecret) {
		t.Fatalf("v0 answer = %d %q", rec.Code, rec.Body.String())
	}
	if h.refScopeRows() != 1 {
		t.Errorf("ref-scope rows = %d, want 1", h.refScopeRows())
	}
}

// TestRefScopeRefListPartialAnswerRefused: a ref list (the advertisement, ls-refs, the push advertisement) asked
// with the agent's range and conditional headers reaches the forge without them, and a forge that still answers it
// with a 2xx other than 200 is a bad answer: 502, a ref-scope row, and no ref line reaches the agent.
func TestRefScopeRefListPartialAnswerRefused(t *testing.T) {
	ask := map[string]string{"Range": "bytes=0-", "If-Range": `"e1"`, "If-Match": `"e1"`, "If-None-Match": `"e1"`,
		"If-Modified-Since": "Mon, 01 Jan 2024 00:00:00 GMT", "If-Unmodified-Since": "Mon, 01 Jan 2024 00:00:00 GMT"}
	refs := pkt(tipMain+" refs/heads/main\n") + pkt(tipSecret+" refs/heads/secret\n") + "0000"
	for _, status := range []int{http.StatusPartialContent, http.StatusNonAuthoritativeInfo} {
		h := newRefScopeHarness(t, scopeMainRelease, func(forgeReq) (int, string) { return status, refs })
		get := func(service string) *httptest.ResponseRecorder {
			req := mustLocalReq(t, http.MethodGet, "/wardyn/gh/Octocat/Hello-World.git/info/refs?service="+service, nil)
			if service == "git-upload-pack" {
				req.Header.Set("Git-Protocol", "version=2")
			}
			for k, v := range ask {
				req.Header.Set(k, v)
			}
			rec := httptest.NewRecorder()
			h.p.ServeHTTP(rec, req)
			return rec
		}
		for name, rec := range map[string]*httptest.ResponseRecorder{
			"advert":         get("git-upload-pack"),
			"ls-refs":        h.post(v2Request("ls-refs", v2Caps, nil), "version=2", ask),
			"receive advert": get("git-receive-pack"),
		} {
			if rec.Code != http.StatusBadGateway || strings.Contains(rec.Body.String(), tipSecret) {
				t.Errorf("%d %s = %d %q, want 502 with no ref line", status, name, rec.Code, rec.Body.String())
			}
		}
		if n := h.refScopeRows(); n != 3 {
			t.Errorf("%d: ref-scope rows = %d, want 3", status, n)
		}
		reqs := h.forge.seen()
		if len(reqs) != 3 {
			t.Fatalf("%d: forge saw %d requests, want 3", status, len(reqs))
		}
		for _, r := range reqs {
			for k := range ask {
				if v := r.header.Get(k); v != "" {
					t.Errorf("%d %s %s: forge got %s: %q, want it dropped", status, r.method, r.query, k, v)
				}
			}
		}
	}
}

func TestRefScopeLsRefsFilters(t *testing.T) {
	ns := "refs/heads/wardyn/"
	h := newRefScopeHarness(t, scopeMainRelease, nil)
	h.forge.answer = listingAnswer(lsRefsLines(
		tipMain+" HEAD symref-target:refs/heads/main",
		tipMain+" refs/heads/main",
		tipRelease+" refs/heads/release/1",
		tipSecret+" refs/heads/secret",
		tipOther+" "+ns+"other-run/x",
		tipOther+" "+ns+h.p.runID.String()+"/y",
		tipSecret+" refs/tags/v2",
		tipTagObj+" refs/tags/v1 peeled:"+tipTagPeel,
		tipSecret+" refs/heads/main2 symref-target:refs/heads/secret",
		tipSecret+" refs/heads/release/odd extra:attr",
		"unborn HEAD symref-target:refs/heads/main",
	))
	rec := h.post(v2Request("ls-refs", v2Caps, []string{"symrefs", "peel", "unborn", "ref-prefix refs/heads/"}), "version=2", nil)
	want := lsRefsLines(
		tipMain+" HEAD symref-target:refs/heads/main",
		tipMain+" refs/heads/main",
		tipRelease+" refs/heads/release/1",
		tipTagObj+" refs/tags/v1 peeled:"+tipTagPeel,
		"unborn HEAD symref-target:refs/heads/main",
	)
	if rec.Code != http.StatusOK || rec.Body.String() != want {
		t.Fatalf("ls-refs = %d\n%q\nwant\n%q", rec.Code, rec.Body.String(), want)
	}
	for _, oid := range []string{tipMain, tipRelease, tipTagObj, tipTagPeel} {
		if !h.p.refTips.has(refScopeRepo, oid) {
			t.Errorf("%s not remembered as a tip", oid)
		}
	}
	for _, oid := range []string{tipSecret, tipOther} {
		if h.p.refTips.has(refScopeRepo, oid) {
			t.Errorf("%s remembered as a tip", oid)
		}
	}
	// HEAD without a symref-target (symrefs not asked) is dropped.
	h.forge.answer = listingAnswer(lsRefsLines(tipMain+" HEAD", tipMain+" refs/heads/main"))
	rec = h.post(v2Request("ls-refs", v2Caps, nil), "version=2", nil)
	if rec.Body.String() != lsRefsLines(tipMain+" refs/heads/main") {
		t.Errorf("HEAD without a symref target was kept: %q", rec.Body.String())
	}
}

func fetchBody(args ...string) string { return v2Request("fetch", v2Caps, args) }

func TestRefScopeFetchTipAllowed(t *testing.T) {
	h := newRefScopeHarness(t, scopeMainRelease, nil)
	h.forge.answer = listingAnswer(lsRefsLines(tipMain + " refs/heads/main"))
	h.post(v2Request("ls-refs", v2Caps, nil), "version=2", nil)
	h.forge.answer = func(forgeReq) (int, string) { return http.StatusOK, "PACK-DATA" }
	body := fetchBody("thin-pack", "no-progress", "ofs-delta", "want "+tipMain, "have "+tipOther, "shallow "+tipParent, "deepen 1", "done")
	rec := h.post(body, "version=2", nil)
	if rec.Code != http.StatusOK || rec.Body.String() != "PACK-DATA" {
		t.Fatalf("fetch = %d %q", rec.Code, rec.Body.String())
	}
	reqs := h.forge.seen()
	if last := reqs[len(reqs)-1]; string(last.body) != body {
		t.Errorf("forge body = %q, want %q", last.body, body)
	}
	if h.forge.mintCount() != 1 {
		t.Errorf("mints = %d, want 1", h.forge.mintCount())
	}
}

func TestRefScopeFetchNonTipRefused(t *testing.T) {
	h := newRefScopeHarness(t, scopeMainRelease, listingAnswer(lsRefsLines(tipMain+" refs/heads/main")))
	h.post(v2Request("ls-refs", v2Caps, nil), "version=2", nil)
	seen := len(h.forge.seen())
	for _, want := range []string{tipSecret, tipParent} {
		rec := h.post(fetchBody("want "+tipMain, "want "+want, "done"), "version=2", nil)
		if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), "not the tip of a branch or tag") {
			t.Errorf("want %s = %d %q", want, rec.Code, rec.Body.String())
		}
	}
	if h.refScopeRows() != 2 {
		t.Errorf("ref-scope rows = %d, want 2", h.refScopeRows())
	}
	// Each refused fetch cost one re-read of the readable refs and was never forwarded.
	reqs := h.forge.seen()
	if len(reqs) != seen+2 {
		t.Fatalf("forge saw %d requests after the listing, want 2 re-reads", len(reqs)-seen)
	}
	for _, r := range reqs[seen:] {
		if !strings.Contains(string(r.body), "command=ls-refs") {
			t.Errorf("a refused fetch reached the forge: %q", r.body)
		}
	}
}

func TestRefScopeFetchArgsRefused(t *testing.T) {
	h := newRefScopeHarness(t, scopeMainRelease, listingAnswer(lsRefsLines(tipMain+" refs/heads/main")))
	h.post(v2Request("ls-refs", v2Caps, nil), "version=2", nil)
	seen := len(h.forge.seen())
	want := "want " + tipMain
	cases := map[string]string{
		"want-ref":        fetchBody(want, "want-ref refs/heads/secret"),
		"deepen-not":      fetchBody(want, "deepen-not refs/heads/x"),
		"deepen-relative": fetchBody(want, "deepen-relative"),
		"filter":          fetchBody(want, "filter blob:none"),
		"packfile-uris":   fetchBody(want, "packfile-uris https"),
		"unknown arg":     fetchBody(want, "frobnicate"),
		"server-option":   v2Request("fetch", append([]string{"server-option=x"}, v2Caps...), []string{want}),
		"session-id":      v2Request("fetch", append([]string{"session-id=x"}, v2Caps...), []string{want}),
		"object-info":     v2Request("object-info", v2Caps, []string{"size", "oid " + tipMain}),
		"bundle-uri":      v2Request("bundle-uri", nil, nil),
		"trailing bytes":  fetchBody(want) + "0000",
		"trailing data":   fetchBody(want) + "x",
		"no flush":        strings.TrimSuffix(fetchBody(want), "0000"),
		"second delim":    strings.Replace(fetchBody(want), "0000", "00010000", 1),
		"response-end":    strings.TrimSuffix(fetchBody(want), "0000") + "0002",
		"NUL in line":     fetchBody(want, "have "+tipOther+"\x00"),
		"inner LF":        v2Request("fetch", v2Caps, []string{want + "\nhave " + tipOther}),
		"upper-case oid":  fetchBody("want " + strings.ToUpper(tipMain)),
		"short oid":       fetchBody("want abc"),
		"deepen sign":     fetchBody(want, "deepen +5"),
		"deepen zero":     fetchBody(want, "deepen 0"),
		"deepen lead 0":   fetchBody(want, "deepen 05"),
		"deepen huge":     fetchBody(want, "deepen 4294967296"),
		"deepen hex":      fetchBody(want, "deepen 0x7fffffff"),
		"deepen octal":    fetchBody(want, "deepen 017777777777"),
		"deepen plus":     fetchBody(want, "deepen +2147483647"),
		"deepen space":    fetchBody(want, "deepen  2147483647"),
		"empty request":   "0000",
		"bad length":      "zzzz",
		"ls-refs arg":     v2Request("ls-refs", v2Caps, []string{"frobnicate"}),
	}
	for name, body := range cases {
		if rec := h.post(body, "version=2", nil); rec.Code < 400 || rec.Code >= 500 {
			t.Errorf("%s = %d %q, want a 4xx refusal", name, rec.Code, rec.Body.String())
		}
	}
	if h.refScopeRows() != len(cases) {
		t.Errorf("ref-scope rows = %d, want %d", h.refScopeRows(), len(cases))
	}
	if len(h.forge.seen()) != seen {
		t.Error("a refused request reached the forge")
	}
	rec := h.post(fetchBody(want, "deepen-relative"), "version=2", nil)
	if !strings.Contains(rec.Body.String(), "use --depth instead of --deepen") {
		t.Errorf("deepen-relative message = %q", rec.Body.String())
	}
}

func TestRefScopeFetchStripsIncludeTag(t *testing.T) {
	h := newRefScopeHarness(t, scopeMainRelease, listingAnswer(lsRefsLines(tipMain+" refs/heads/main")))
	h.post(v2Request("ls-refs", v2Caps, nil), "version=2", nil)
	h.forge.answer = func(forgeReq) (int, string) { return http.StatusOK, "PACK" }
	rec := h.post(fetchBody("thin-pack", "include-tag", "ofs-delta", "want "+tipMain, "done"), "version=2", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("fetch = %d %q", rec.Code, rec.Body.String())
	}
	reqs := h.forge.seen()
	got := string(reqs[len(reqs)-1].body)
	if want := fetchBody("thin-pack", "ofs-delta", "want "+tipMain, "done"); got != want {
		t.Errorf("forwarded body = %q, want %q", got, want)
	}
	if strings.Contains(got, "include-tag") {
		t.Error("include-tag was forwarded")
	}
}

func TestRefScopeFetchRefusesInfiniteDeepen(t *testing.T) {
	h := newRefScopeHarness(t, scopeMainRelease, listingAnswer(lsRefsLines(tipMain+" refs/heads/main")))
	h.post(v2Request("ls-refs", v2Caps, nil), "version=2", nil)
	h.forge.answer = func(forgeReq) (int, string) { return http.StatusOK, "PACK" }
	mints, seen := h.forge.mintCount(), len(h.forge.seen())
	rec := h.post(fetchBody("want "+tipMain, "shallow "+tipParent, "deepen 2147483647", "done"), "version=2", nil)
	if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(),
		"wardyn: the fetch argument deepen 2147483647 is not available for a ref-scoped repository; use --depth") {
		t.Fatalf("deepen 2147483647 = %d %q", rec.Code, rec.Body.String())
	}
	if h.refScopeRows() != 1 || h.forge.mintCount() != mints || len(h.forge.seen()) != seen {
		t.Errorf("rows=%d mints=%d->%d forge=%d->%d, want one row and no mint or forward",
			h.refScopeRows(), mints, h.forge.mintCount(), seen, len(h.forge.seen()))
	}
	for _, n := range []string{"5", "2147483646"} {
		if rec := h.post(fetchBody("want "+tipMain, "shallow "+tipParent, "deepen "+n, "done"), "version=2", nil); rec.Code != http.StatusOK {
			t.Errorf("deepen %s = %d %q, want forwarded", n, rec.Code, rec.Body.String())
		}
	}
}

func TestRefScopeEmptyListReadsNothing(t *testing.T) {
	for name, list := range map[string][]string{"empty": {}, "nil": nil} {
		t.Run(name, func(t *testing.T) {
			h := newRefScopeHarness(t, map[string][]string{refScopeRepo: list},
				listingAnswer(lsRefsLines(tipMain+" HEAD symref-target:refs/heads/main", tipMain+" refs/heads/main")))
			rec := h.post(v2Request("ls-refs", v2Caps, []string{"symrefs"}), "version=2", nil)
			if rec.Code != http.StatusOK || rec.Body.String() != "0000" {
				t.Fatalf("ls-refs = %d %q, want an empty listing", rec.Code, rec.Body.String())
			}
			if rec := h.post(fetchBody("want "+tipMain, "done"), "version=2", nil); rec.Code != http.StatusForbidden {
				t.Errorf("fetch = %d, want 403", rec.Code)
			}
		})
	}
}

func TestRefScopeKeysFoldByMeet(t *testing.T) {
	got := canonicalGitReadRefs(map[string][]string{
		"Octocat/Hello-World": {"refs/heads/*"},
		"octocat/hello-world": {"refs/heads/a/*", "refs/tags/v1"},
		"Empty/Repo":          nil,
	})
	if !slices.Equal(got["octocat/hello-world"], []string{"refs/heads/a/*"}) {
		t.Errorf("folded keys = %v, want the narrower list", got["octocat/hello-world"])
	}
	if l, ok := got["empty/repo"]; !ok || len(l) != 0 {
		t.Errorf("nil list: present=%v list=%v, want a key kept with nothing readable", ok, l)
	}
}

func gz(t *testing.T, s string) string {
	t.Helper()
	var b bytes.Buffer
	zw := gzip.NewWriter(&b)
	if _, err := zw.Write([]byte(s)); err != nil || zw.Close() != nil {
		t.Fatal("gzip")
	}
	return b.String()
}

func TestRefScopeGzipBody(t *testing.T) {
	h := newRefScopeHarness(t, scopeMainRelease, listingAnswer(lsRefsLines(tipMain+" refs/heads/main")))
	req := v2Request("ls-refs", v2Caps, nil)
	rec := h.post(gz(t, req), "version=2", map[string]string{"Content-Encoding": "gzip"})
	if rec.Code != http.StatusOK {
		t.Fatalf("gzip request = %d %q", rec.Code, rec.Body.String())
	}
	got := h.forge.seen()[0]
	if string(got.body) != req || got.header.Get("Content-Encoding") != "" {
		t.Errorf("forge saw %q with Content-Encoding %q, want the decoded request, identity", got.body, got.header.Get("Content-Encoding"))
	}
}

func TestRefScopeOtherEncodingRefused(t *testing.T) {
	h := newRefScopeHarness(t, scopeMainRelease, listingAnswer(lsRefsLines()))
	for _, enc := range []string{"br", "deflate", "gzip, gzip", "zstd"} {
		rec := h.post(v2Request("ls-refs", v2Caps, nil), "version=2", map[string]string{"Content-Encoding": enc})
		if rec.Code != http.StatusUnsupportedMediaType {
			t.Errorf("%q = %d, want 415", enc, rec.Code)
		}
	}
	if rec := h.post(gz(t, "x"), "version=2", map[string]string{"Content-Encoding": "gzip"}); rec.Code != http.StatusBadRequest {
		t.Errorf("a gzip body that is not v2 = %d, want 400", rec.Code)
	}
	big := strings.Repeat("a", maxRefScopeRequest+1)
	if rec := h.post(gz(t, big), "version=2", map[string]string{"Content-Encoding": "gzip"}); rec.Code != http.StatusRequestEntityTooLarge {
		t.Errorf("an oversize decoded body = %d, want 413", rec.Code)
	}
	if len(h.forge.seen()) != 0 {
		t.Error("a refused request reached the forge")
	}
}

func TestRefTipCacheCap(t *testing.T) {
	var c refTipCache
	first := make([]string, maxRefTipsPerRepo)
	for i := range first {
		first[i] = strings.Repeat("0", 30) + itoaPad(i)
	}
	c.add("a/b", first)
	c.add("c/d", []string{"x"})
	if !c.has("a/b", first[0]) || !c.has("a/b", first[len(first)-1]) {
		t.Fatal("a full cache lost a tip")
	}
	c.add("a/b", []string{"new1", "new2"})
	if c.has("a/b", first[0]) || !c.has("a/b", "new1") || !c.has("a/b", "new2") {
		t.Error("past the cap, the cache did not start again from the new answer")
	}
	if !c.has("c/d", "x") {
		t.Error("another repository lost its tips")
	}
}

func itoaPad(i int) string {
	const digits = "0123456789"
	b := make([]byte, 10)
	for k := len(b) - 1; k >= 0; k-- {
		b[k] = digits[i%10]
		i /= 10
	}
	return string(b)
}

func TestReadPktV2(t *testing.T) {
	r := strings.NewReader("0000000100020004" + pkt("hi") + "0003")
	for i, want := range []pktKind{pktFlush, pktDelim, pktEnd, pktData, pktData} {
		kind, _, err := readPktV2(r)
		if err != nil || kind != want {
			t.Fatalf("pkt %d = %v %v, want %v", i, kind, err, want)
		}
	}
	if _, _, err := readPktV2(r); err == nil {
		t.Error("length 3 accepted")
	}
	if _, _, err := readPktV2(strings.NewReader("fff1")); err == nil {
		t.Error("an over-limit length was accepted")
	}
}
