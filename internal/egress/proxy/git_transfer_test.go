// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package proxy

import (
	"bytes"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/adoscope"
	"github.com/cjohnstoniv/wardyn/internal/egress"
)

const gitMintPath = "/api/v1/internal/credentials/mint"

// transferRows is the git transfer rows the sink wrote, in order.
func transferRows(t *testing.T, buf fmt.Stringer) []egress.DecisionLog {
	t.Helper()
	var out []egress.DecisionLog
	for _, d := range emitted(t, buf) {
		if d.GitTransfer != nil {
			out = append(out, d)
		}
	}
	return out
}

// newGitAnswerUpstream is newGitBrokerUpstream with the forge's answer under the test's control: it reads the
// request body, then runs answer. The mint route answers a github_token as the shared fixture does.
func newGitAnswerUpstream(t *testing.T, answer func(w http.ResponseWriter, body []byte)) *httptest.Server {
	t.Helper()
	exp := time.Now().Add(time.Hour).UTC().Format(time.RFC3339)
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == gitMintPath {
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"kind":"github_token","token":"T","jti":"j","expires_at":"`+exp+`"}`)
			return
		}
		body, _ := io.ReadAll(r.Body)
		answer(w, body)
	}))
	t.Cleanup(srv.Close)
	return srv
}

// brokenWriter is a client that has gone away: its writes fail.
type brokenWriter struct{ *httptest.ResponseRecorder }

func (brokenWriter) Write([]byte) (int, error) { return 0, io.ErrClosedPipe }

// A request the forge answered writes one transfer row after its allow row: the request body bytes sent and the
// answer body bytes read, with the lane's own allow source.
func TestGitTransferRowCountsBothWays(t *testing.T) {
	up := newGitBrokerUpstream(t, "gh-inst-token")
	p, buf := newGitBrokerProxy(t, map[string]uuid.UUID{"octocat/hello-world": uuid.New()}, upstreamAddr(up.srv))

	const reqBody = "0011command=fetch"
	rec := httptest.NewRecorder()
	p.ServeHTTP(rec, mustLocalReq(t, http.MethodPost, "/wardyn/gh/octocat/Hello-World.git/git-upload-pack", strings.NewReader(reqBody)))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d body=%q", rec.Code, rec.Body.String())
	}

	rows := emitted(t, buf)
	last := rows[len(rows)-1]
	if len(rows) < 2 || last.GitTransfer == nil || rows[len(rows)-2].GitTransfer != nil || rows[len(rows)-2].RuleSource != ruleSourceGit {
		t.Fatalf("rows = %+v, want the allow row and then the transfer row", rows)
	}
	want := egress.GitTransfer{BytesOut: int64(len(reqBody)), BytesIn: int64(len("git-pack-data")), Ending: egress.GitTransferComplete}
	if *last.GitTransfer != want || last.RuleSource != ruleSourceGit || last.Decision != egress.Allow || last.Request.Host != githubHost {
		t.Fatalf("transfer row = %+v %+v, want %+v on %s from %s", last, *last.GitTransfer, want, ruleSourceGit, githubHost)
	}
	if n := len(transferRows(t, buf)); n != 1 {
		t.Fatalf("%d transfer rows, want 1", n)
	}
}

// The client going away mid-answer ends the transfer "cut", having read only part of the answer.
func TestGitTransferRowCutWhenRelayStops(t *testing.T) {
	const answerBytes = 1 << 20
	srv := newGitAnswerUpstream(t, func(w http.ResponseWriter, _ []byte) {
		chunk := bytes.Repeat([]byte("x"), 32<<10)
		for range answerBytes / len(chunk) {
			if _, err := w.Write(chunk); err != nil {
				return
			}
		}
	})
	p, buf := newGitBrokerProxy(t, map[string]uuid.UUID{"octocat/hello-world": uuid.New()}, upstreamAddr(srv))

	p.ServeHTTP(brokenWriter{httptest.NewRecorder()}, mustLocalReq(t, http.MethodPost,
		"/wardyn/gh/octocat/Hello-World.git/git-upload-pack", strings.NewReader("0011command=fetch")))

	rows := transferRows(t, buf)
	if len(rows) != 1 || rows[0].GitTransfer.Ending != egress.GitTransferCut || rows[0].GitTransfer.BytesIn >= answerBytes {
		t.Fatalf("transfer rows = %+v, want one cut before the whole %d-byte answer", rows, answerBytes)
	}
	if rows[0].GitTransfer.AuditOutcome() != "failure" {
		t.Fatalf("outcome = %q, want failure for a cut transfer", rows[0].GitTransfer.AuditOutcome())
	}
}

// The git_pat lane writes its row under its own allow source, and the Azure DevOps lane's real clone writes one
// per request it answered.
func TestGitTransferOnPATAndADOLanes(t *testing.T) {
	up := newPATBrokerUpstream(t, "T", "oauth2")
	p, buf := newPATBrokerProxy(t, map[string]PATGrant{"gitlab.com": {GrantID: uuid.New()}}, upstreamAddr(up.srv))
	rec := httptest.NewRecorder()
	p.ServeHTTP(rec, mustLocalReq(t, http.MethodPost, "/wardyn/git/gitlab.com/org/repo.git/git-upload-pack", strings.NewReader("0011command=fetch")))
	if rec.Code != http.StatusOK {
		t.Fatalf("git_pat status = %d body=%q", rec.Code, rec.Body.String())
	}
	rows := transferRows(t, buf)
	want := egress.GitTransfer{BytesOut: 17, BytesIn: int64(len("git-pack-data")), Ending: egress.GitTransferComplete}
	if len(rows) != 1 || *rows[0].GitTransfer != want || rows[0].RuleSource != ruleSourcePAT || rows[0].Request.Host != "gitlab.com" {
		t.Fatalf("git_pat transfer rows = %+v, want one %+v on %s", rows, want, ruleSourcePAT)
	}

	h := newADOGitHarness(t, adoscope.CapCodeRead)
	h.clone(t, "https://acme@dev.azure.com/acme/proj/_git/app")
	h.finish(t)
	ado := transferRows(t, h.sink)
	if len(ado) < 2 {
		t.Fatalf("ado transfer rows = %d, want one per answered request (the advertisement and the upload-pack)", len(ado))
	}
	for _, d := range ado {
		if d.RuleSource != ruleSourceADOGit || d.Request.Host != "dev.azure.com" || d.GitTransfer.Ending != egress.GitTransferComplete || d.GitTransfer.BytesIn == 0 {
			t.Fatalf("ado transfer row = %+v %+v, want a complete %s row on dev.azure.com with bytes read", d, *d.GitTransfer, ruleSourceADOGit)
		}
	}
}

// Azure DevOps refuses the injected header and the credential refresh then fails: the run got the proxy's refusal,
// not the answer the proxy drained, so the row is not complete.
func TestGitTransferADOFailedRefreshIsNotComplete(t *testing.T) {
	h, front, cp, old := newReresolveGitHarness(t, true, adoscope.CapProjectRead, adoscope.CapCodeRead, adoscope.CapWorkRead)
	front.setRefuse(refuseToken(old.value, http.StatusUnauthorized))
	cp.lockNext(1) // the refresh answers 423 and no hold is wired, so it fails
	resp, err := http.Get(h.proxy + "/wardyn/git/dev.azure.com/acme/proj/_git/app/info/refs?service=git-upload-pack")
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("status = %d, want the proxy's refusal", resp.StatusCode)
	}
	h.finish(t)
	rows := transferRows(t, h.sink)
	if len(rows) != 1 || rows[0].GitTransfer.Ending != egress.GitTransferCut || rows[0].GitTransfer.AuditOutcome() != "failure" {
		t.Fatalf("transfer rows = %+v, want one cut row", rows)
	}
}

// The refresh works, but the resend then fails (the upstream drops the connection): the run got the proxy's 502, not the
// answer the first send's drain read to its end, so the row is not complete either.
func TestGitTransferADOFailedResendIsNotComplete(t *testing.T) {
	front := &adoFront{}
	old := newADOPAT("auth-1")
	h := newADOGitHarnessFront(t, func(p *Proxy, token string) {
		newStaleCP(t, adoPAT{value: token, jti: "auth-2"}, old.jti).wire(p.inject, old, "dev.azure.com", "acme.visualstudio.com")
	}, func(next http.Handler) http.Handler {
		inner := front.wrap(next)
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			token := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
			if _, pass, ok := r.BasicAuth(); ok {
				token = pass
			}
			if token != old.value {
				panic(http.ErrAbortHandler) // the resend, with the refreshed credential, never gets an answer
			}
			inner.ServeHTTP(w, r)
		})
	}, adoscope.CapProjectRead, adoscope.CapCodeRead, adoscope.CapWorkRead)
	front.setRefuse(refuseToken(old.value, http.StatusUnauthorized))
	resp, err := http.Get(h.proxy + "/wardyn/git/dev.azure.com/acme/proj/_git/app/info/refs?service=git-upload-pack")
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusBadGateway {
		t.Fatalf("status = %d, want the proxy's 502 for the failed resend", resp.StatusCode)
	}
	if got := tokensOf(front.requests("/info/refs")); len(got) != 1 || got[0] != old.value {
		t.Fatalf("the front saw %v, want only the first send (the resend never reaches its handler)", got)
	}
	h.finish(t)
	rows := transferRows(t, h.sink)
	if len(rows) != 1 || rows[0].GitTransfer.Ending != egress.GitTransferCut || rows[0].GitTransfer.AuditOutcome() != "failure" {
		t.Fatalf("transfer rows = %+v, want one cut row", rows)
	}
}

// One counter passed through a retried send counts both sends' request bodies and both answers' bytes, and the
// ending is the later answer's.
func TestGitTransferCountsEverySend(t *testing.T) {
	x := newGitTransfer("dev.azure.com")
	send := func(body, answer string) *http.Response {
		req := httptest.NewRequest(http.MethodPost, "https://dev.azure.com/o/p/_git/r/git-upload-pack", strings.NewReader(body))
		x.sends(req)
		if n, err := io.Copy(io.Discard, req.Body); err != nil || n != int64(len(body)) {
			t.Fatalf("request body read %d, %v", n, err)
		}
		resp := &http.Response{Body: io.NopCloser(strings.NewReader(answer))}
		x.answer(resp)
		return resp
	}
	first := send("12345", "refused")
	if _, err := io.Copy(io.Discard, first.Body); err != nil { // the drained first answer
		t.Fatal(err)
	}
	second := send("12345", "pack")
	if got := (egress.GitTransfer{BytesOut: x.out.Load(), BytesIn: x.in.Load()}); got.BytesOut != 10 || got.BytesIn != 7 {
		t.Fatalf("after the retry's send: %+v, want 10 out and 7 in", got)
	}
	if x.eof.Load() {
		t.Fatal("the later answer was not read yet, but the transfer reads as complete")
	}
	_, _ = io.Copy(io.Discard, second.Body)
	if x.out.Load() != 10 || x.in.Load() != 11 || !x.eof.Load() {
		t.Fatalf("out %d in %d eof %v, want 10, 11, true", x.out.Load(), x.in.Load(), x.eof.Load())
	}
}

// A request refused before it was forwarded writes no transfer row, on either lane.
func TestGitTransferNoRowWhenRefused(t *testing.T) {
	up := newGitBrokerUpstream(t, "unused")
	p, buf := newGitBrokerProxy(t, map[string]uuid.UUID{"octocat/hello-world": uuid.New()}, upstreamAddr(up.srv))
	rec := httptest.NewRecorder()
	p.ServeHTTP(rec, mustLocalReq(t, http.MethodPost, "/wardyn/gh/attacker/evil.git/git-upload-pack", strings.NewReader("0011command=fetch")))
	if rec.Code != http.StatusForbidden || len(transferRows(t, buf)) != 0 {
		t.Fatalf("app lane: status %d, %d transfer rows; want 403 and none", rec.Code, len(transferRows(t, buf)))
	}

	pp, pbuf := newPATBrokerProxy(t, map[string]PATGrant{"gitlab.com": {GrantID: uuid.New()}}, upstreamAddr(up.srv))
	rec = httptest.NewRecorder()
	pp.ServeHTTP(rec, mustLocalReq(t, http.MethodPost, "/wardyn/git/evil.example/org/repo.git/git-upload-pack", strings.NewReader("0011command=fetch")))
	if rec.Code != http.StatusForbidden || len(transferRows(t, pbuf)) != 0 {
		t.Fatalf("git_pat lane: status %d, %d transfer rows; want 403 and none", rec.Code, len(transferRows(t, pbuf)))
	}
}

// Behind a runner's sink the row and its reservation need the runner and its organisation at record version 4:
// below that, no row and no second reservation; at 4, one reservation held while the request is in flight and one
// row queued at version 4.
func TestGitTransferRunnerSinkBelowV4(t *testing.T) {
	for _, tc := range []struct {
		name         string
		readerV, org int
		wantHeld     int
		wantRows     int
	}{{"runner at 3", 3, 3, 1, 0}, {"organisation at 3", 4, 3, 1, 0}, {"both at 4", 4, 4, 2, 1}} {
		t.Run(tc.name, func(t *testing.T) {
			var sink atomic.Pointer[remoteSink]
			var held atomic.Int64
			srv := newGitAnswerUpstream(t, func(w http.ResponseWriter, _ []byte) {
				if rs := sink.Load(); rs != nil {
					rs.mu.Lock()
					held.Store(int64(len(rs.res)))
					rs.mu.Unlock()
				}
				_, _ = io.WriteString(w, "git-pack-data")
			})
			p, _ := newGitBrokerProxy(t, map[string]uuid.UUID{"octocat/hello-world": uuid.New()}, upstreamAddr(srv))
			rs, f := startedSink(t)
			p.sink = &decisionSink{remote: rs}
			acceptAs(t, rs, f.next(), SinkFrame{Gen: 1, RecordVersion: tc.readerV, OrgRecordVersion: tc.org}, 10)
			sink.Store(rs)

			rec := httptest.NewRecorder()
			p.ServeHTTP(rec, mustLocalReq(t, http.MethodPost, "/wardyn/gh/octocat/Hello-World.git/git-upload-pack", strings.NewReader("0011command=fetch")))
			if rec.Code != http.StatusOK {
				t.Fatalf("status = %d body=%q", rec.Code, rec.Body.String())
			}
			if got := int(held.Load()); got != tc.wantHeld {
				t.Fatalf("%d reservations held while the forge answered, want %d", got, tc.wantHeld)
			}
			rows := 0
			for _, b := range queued(t, rs) {
				if b.Decision.GitTransfer != nil {
					rows++
					if b.V != 4 {
						t.Fatalf("transfer record at version %d, want 4", b.V)
					}
				}
			}
			if rows != tc.wantRows {
				t.Fatalf("%d transfer records queued, want %d", rows, tc.wantRows)
			}
			rs.mu.Lock()
			left := len(rs.res)
			rs.mu.Unlock()
			if left != 0 {
				t.Fatalf("%d reservations left after the request ended, want 0", left)
			}
		})
	}
}
