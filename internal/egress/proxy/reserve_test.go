// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package proxy

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/egress"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// reserveEvents is the order in which a fake control plane and a fake upstream were reached.
type reserveEvents struct {
	mu sync.Mutex
	ev []string
}

func (e *reserveEvents) add(s string) {
	e.mu.Lock()
	e.ev = append(e.ev, s)
	e.mu.Unlock()
}

func (e *reserveEvents) list() []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return append([]string(nil), e.ev...)
}

// reserveCP is a control plane's reserve route: it records what it was sent, answers status, and holds the answer
// while hang is set.
type reserveCP struct {
	srv    *httptest.Server
	events *reserveEvents
	status atomic.Int32
	hang   atomic.Bool
	quit   chan struct{}

	mu     sync.Mutex
	bodies []reserveBody
	raw    []string
}

func newReserveCP(t *testing.T, events *reserveEvents) *reserveCP {
	t.Helper()
	c := &reserveCP{events: events, quit: make(chan struct{})}
	c.status.Store(http.StatusAccepted)
	c.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/api/v1/internal/egress/reserve" || r.Header.Get("Authorization") != "Bearer tok" {
			http.Error(w, "unexpected", http.StatusTeapot)
			return
		}
		raw, _ := io.ReadAll(r.Body)
		dec := json.NewDecoder(bytes.NewReader(raw))
		dec.DisallowUnknownFields()
		var b reserveBody
		if err := dec.Decode(&b); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if strings.Contains(b.Path, "?") { // the control plane refuses a path that holds a query
			http.Error(w, "path with a query", http.StatusBadRequest)
			return
		}
		c.mu.Lock()
		c.bodies = append(c.bodies, b)
		c.raw = append(c.raw, string(raw))
		c.mu.Unlock()
		events.add("reserve")
		if c.hang.Load() {
			select {
			case <-r.Context().Done():
			case <-c.quit:
			}
			return
		}
		w.WriteHeader(int(c.status.Load()))
	}))
	t.Cleanup(func() { close(c.quit); c.srv.Close() })
	return c
}

func (c *reserveCP) reserver(timeout time.Duration) *reserver {
	rs := newReserver(c.srv.URL, newTokenSource("tok"), c.srv.Client())
	rs.timeout = timeout
	return rs
}

func (c *reserveCP) posted() []reserveBody {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]reserveBody(nil), c.bodies...)
}

// reservingProxy is newTestProxy for a run that reserves: its upstream records when it was reached.
func reservingProxy(t *testing.T, events *reserveEvents) (*Proxy, *bytes.Buffer, *reserveCP, *atomic.Int32) {
	t.Helper()
	var hits atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		events.add("upstream")
		_, _ = io.WriteString(w, "sent")
	}))
	t.Cleanup(upstream.Close)
	p, buf := newTestProxy(t, types.RunPolicySpec{AllowedDomains: []string{"allowed.test"}}, upstreamAddr(upstream), nil, nil)
	cp := newReserveCP(t, events)
	p.reserve = cp.reserver(spoolAdmitTimeout)
	return p, buf, cp, &hits
}

func serve(p *Proxy, method, rawurl string) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(method, rawurl, nil)
	req.RequestURI = rawurl
	p.ServeHTTP(rec, req)
	return rec
}

func reqWith(t *testing.T, method string, ctx context.Context) *http.Request {
	t.Helper()
	req, err := http.NewRequestWithContext(ctx, method, "http://allowed.test/x", nil)
	if err != nil {
		t.Fatal(err)
	}
	return req
}

func TestMustRecordClass(t *testing.T) {
	p := newProxy(Options{RunID: uuid.New(), Policy: CompilePolicy(types.RunPolicySpec{})})
	bg := context.Background()
	apID := uuid.New()
	for _, c := range []struct {
		name   string
		method string
		ctx    context.Context
		cause  string
	}{
		{"a bare GET", http.MethodGet, withBareSend(bg), ""},
		{"a bare HEAD", http.MethodHead, withBareSend(bg), ""},
		{"a bare OPTIONS", http.MethodOptions, withBareSend(bg), ""},
		{"a bare get, another method than GET", "get", withBareSend(bg), reserveCauseMutating},
		{"a bare Head", "Head", withBareSend(bg), reserveCauseMutating},
		{"a bare options", "options", withBareSend(bg), reserveCauseMutating},
		{"a GET with a credential", http.MethodGet, bg, reserveCauseCredential},
		{"a bare POST", http.MethodPost, withBareSend(bg), reserveCauseMutating},
		{"a bare DELETE", http.MethodDelete, withBareSend(bg), reserveCauseMutating},
		{"a POST with a credential names the credential", http.MethodPost, bg, reserveCauseCredential},
		{"an approval-released GET", http.MethodGet, withBareSend(withApprovalReleased(bg, &apID)), reserveCauseApproval},
		{"an approval released with no id known", http.MethodGet, withBareSend(withApprovalReleased(bg, nil)), reserveCauseApproval},
		{"an approval-released POST names the approval", http.MethodPost, withApprovalReleased(bg, &apID), reserveCauseApproval},
		{"an exact send", http.MethodGet, withBareSend(context.WithValue(bg, exactSendKey{}, true)), reserveCauseApproval},
		{"a host call the gate admitted", http.MethodGet, withBareSend(context.WithValue(bg, hostCallAdmittedKey{}, "sha")), reserveCauseApproval},
		{"a proxy's own send", http.MethodPost, withProxyOwnSend(bg), ""},
		{"a proxy's own send that an approval touched", http.MethodGet, withProxyOwnSend(withApprovalReleased(bg, &apID)), ""},
	} {
		cause, ok := p.mustRecord(reqWith(t, c.method, c.ctx))
		if cause != c.cause || ok != (c.cause != "") {
			t.Errorf("%s: mustRecord = %q, %v; want %q", c.name, cause, ok, c.cause)
		}
	}
}

// A plain-lane request nothing was added to is bare; one an injection rule fills is not.
func TestPlainLaneMarksOnlyAnUninjectedSendBare(t *testing.T) {
	events := &reserveEvents{}
	p, _, cp, _ := reservingProxy(t, events)
	if rec := serve(p, http.MethodGet, "http://allowed.test/read"); rec.Code != http.StatusOK {
		t.Fatalf("bare GET: status %d", rec.Code)
	}
	if n := len(cp.posted()); n != 0 {
		t.Fatalf("a bare GET reserved %d times, want 0", n)
	}
	if rec := serve(p, http.MethodPost, "http://allowed.test/write"); rec.Code != http.StatusOK {
		t.Fatalf("POST: status %d", rec.Code)
	}
	if got := cp.posted(); len(got) != 1 || got[0].Cause != reserveCauseMutating {
		t.Fatalf("a bare POST reserved %+v, want one mutating", got)
	}
}

func TestReserveBeforeSendAndRowNamesIt(t *testing.T) {
	events := &reserveEvents{}
	p, buf, cp, hits := reservingProxy(t, events)
	rec := serve(p, http.MethodPost, "http://allowed.test/write?k=v")
	if rec.Code != http.StatusOK || rec.Body.String() != "sent" {
		t.Fatalf("status %d body %q", rec.Code, rec.Body.String())
	}
	if got := events.list(); len(got) != 2 || got[0] != "reserve" || got[1] != "upstream" {
		t.Fatalf("order = %v, want the reserve before the upstream send", got)
	}
	posted := cp.posted()
	if len(posted) != 1 || hits.Load() != 1 {
		t.Fatalf("%d reserves and %d sends, want one each", len(posted), hits.Load())
	}
	b := posted[0]
	if b.ID == uuid.Nil || b.Host != "allowed.test" || b.Port != 80 || b.Method != http.MethodPost || b.Path != "/write" || b.Cause != reserveCauseMutating {
		t.Fatalf("reserve body = %+v", b)
	}
	if strings.Contains(cp.raw[0], "k=v") {
		t.Fatalf("the reserve carries the query: %s", cp.raw[0])
	}
	d := lastDecision(t, buf)
	if d.Decision != egress.Allow || d.Reservation == nil || *d.Reservation != b.ID {
		t.Fatalf("final row = %s reservation %v, want an allow naming %s", d.Decision, d.Reservation, b.ID)
	}
}

func TestReserveRefusedAnswers503RetryAfter(t *testing.T) {
	events := &reserveEvents{}
	p, buf, cp, hits := reservingProxy(t, events)
	cp.status.Store(http.StatusServiceUnavailable)
	rec := serve(p, http.MethodPost, "http://allowed.test/write")
	if rec.Code != http.StatusServiceUnavailable || rec.Header().Get("Retry-After") != "1" ||
		rec.Header().Get("X-Should-Retry") != "true" || rec.Header().Get("X-Wardyn-Reason") != reasonAuditUnavailable {
		t.Fatalf("status %d headers %v body %q", rec.Code, rec.Header(), rec.Body.String())
	}
	if hits.Load() != 0 {
		t.Fatalf("the upstream got %d requests, want 0", hits.Load())
	}
	var denies int
	for _, line := range strings.Split(strings.TrimSpace(buf.String()), "\n") {
		var d egress.DecisionLog
		if json.Unmarshal([]byte(line), &d) == nil && d.RuleSource == ruleSourceReserveUnavailable {
			denies++
			if d.Decision != egress.Deny || d.Reservation != nil {
				t.Errorf("deny row = %+v, want a deny with no reservation", d)
			}
		}
		if strings.Contains(line, `"decision":"allow"`) {
			t.Errorf("an allow row after a refused send: %s", line)
		}
	}
	if denies != 1 {
		t.Fatalf("%d %s rows, want 1: %s", denies, ruleSourceReserveUnavailable, buf.String())
	}
}

// A case-distinct method is reserved under the spelling the host receives.
func TestReserveKeepsTheMethodSpelling(t *testing.T) {
	events := &reserveEvents{}
	p, _, cp, hits := reservingProxy(t, events)
	rec := serve(p, "get", "http://allowed.test/x")
	if rec.Code != http.StatusOK || hits.Load() != 1 {
		t.Fatalf("status %d upstream hits %d, want the send made once reserved", rec.Code, hits.Load())
	}
	if posted := cp.posted(); len(posted) != 1 || posted[0].Method != "get" || posted[0].Cause != reserveCauseMutating {
		t.Fatalf("reserves = %+v, want one naming method %q, cause %q", posted, "get", reserveCauseMutating)
	}
}

// A reserve route that answers with a redirect kept no record, whatever the redirect's target answers: the send is
// refused, and the redirect is never followed.
func TestReserveRedirectRefuses(t *testing.T) {
	for _, code := range []int{http.StatusMovedPermanently, http.StatusFound, http.StatusSeeOther, http.StatusTemporaryRedirect, http.StatusPermanentRedirect} {
		var followed atomic.Int32
		cp := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/ok" {
				followed.Add(1)
				return
			}
			http.Redirect(w, r, "/ok", code)
		}))
		p, buf, _, hits := reservingProxy(t, &reserveEvents{})
		p.reserve = newReserver(cp.URL, newTokenSource("tok"), cp.Client())
		rec := serve(p, http.MethodPost, "http://allowed.test/write")
		cp.Close()
		if rec.Code != http.StatusServiceUnavailable || rec.Header().Get("X-Wardyn-Reason") != reasonAuditUnavailable || hits.Load() != 0 || followed.Load() != 0 {
			t.Errorf("%d: status %d reason %q upstream hits %d redirects followed %d, want a 503 audit_unavailable and nothing sent",
				code, rec.Code, rec.Header().Get("X-Wardyn-Reason"), hits.Load(), followed.Load())
		}
		if !strings.Contains(buf.String(), ruleSourceReserveUnavailable) {
			t.Errorf("%d: no %s row: %s", code, ruleSourceReserveUnavailable, buf.String())
		}
	}
}

func TestReserveTimeoutRefuses(t *testing.T) {
	events := &reserveEvents{}
	p, _, cp, hits := reservingProxy(t, events)
	cp.hang.Store(true)
	p.reserve = cp.reserver(200 * time.Millisecond)
	start := time.Now()
	rec := serve(p, http.MethodPost, "http://allowed.test/write")
	if took := time.Since(start); took > spoolAdmitTimeout+time.Second {
		t.Fatalf("answered after %v", took)
	}
	if rec.Code != http.StatusServiceUnavailable || rec.Header().Get("Retry-After") != "1" || hits.Load() != 0 {
		t.Fatalf("status %d Retry-After %q upstream hits %d", rec.Code, rec.Header().Get("Retry-After"), hits.Load())
	}
	if spoolAdmitTimeout != 5*time.Second || newReserver("http://x", nil, nil).timeout != spoolAdmitTimeout {
		t.Fatalf("the reserve timeout is not the admission timeout")
	}
}

func TestReserveOffWithoutKey(t *testing.T) {
	events := &reserveEvents{}
	p, _, cp, hits := reservingProxy(t, events)
	p.reserve = nil
	if rec := serve(p, http.MethodPost, "http://allowed.test/write"); rec.Code != http.StatusOK || hits.Load() != 1 {
		t.Fatalf("status %d hits %d", rec.Code, hits.Load())
	}
	if n := len(cp.posted()); n != 0 {
		t.Fatalf("%d reserves with the key off", n)
	}
	cfg := &Config{RunID: uuid.New(), ControlPlaneURL: cp.srv.URL}
	s, err := configuredDecisionSink(cfg, newTokenSource("tok"), cp.srv.Client(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.close(context.Background()) }()
	if s.reserveAt != nil {
		t.Fatal("a sink was given a reserver with the key off")
	}
}

// The key acts only with the control-plane sink: a runner's spool admits every request itself.
func TestReserveOffWithRunnerSink(t *testing.T) {
	events := &reserveEvents{}
	cp := newReserveCP(t, events)
	id := uuid.New()
	cfg := &Config{RunID: id, ControlPlaneURL: cp.srv.URL, DecisionSpoolDir: preparedTestSpool(t, id), ReserveMustRecord: true}
	s, err := configuredDecisionSink(cfg, newTokenSource("tok"), cp.srv.Client(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.close(context.Background()) }()
	if s.local == nil || s.reserveAt != nil {
		t.Fatalf("spool sink: local %v reserver %v, want a spool and no reserver", s.local != nil, s.reserveAt != nil)
	}
	cfg = &Config{RunID: uuid.New(), ControlPlaneURL: cp.srv.URL, ReserveMustRecord: true}
	cs, err := configuredDecisionSink(cfg, newTokenSource("tok"), cp.srv.Client(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = cs.close(context.Background()) }()
	if cs.reserveAt == nil || cs.reserveAt.endpoint != cp.srv.URL+"/api/v1/internal/egress/reserve" || cs.reserveAt.timeout != spoolAdmitTimeout {
		t.Fatalf("control-plane sink reserver = %+v, want the reserve route and the admission timeout", cs.reserveAt)
	}
}

// waitEvents waits until n events have been recorded.
func waitEvents(t *testing.T, e *reserveEvents, n int) []string {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if got := e.list(); len(got) >= n {
			return got
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("events = %v, want %d", e.list(), n)
	return nil
}

func TestTunnelReservedBeforeDial(t *testing.T) {
	events := &reserveEvents{}
	cp := newReserveCP(t, events)
	addr := upstreamThat(t, func(c net.Conn) { events.add("dial"); _, _ = io.Copy(io.Discard, c) })
	p, _ := newTestProxy(t, types.RunPolicySpec{AllowedDomains: []string{"tls.test"}}, addr, nil, nil)
	p.reserve = cp.reserver(spoolAdmitTimeout)
	proxyURL, done := serveTunnelProxy(t, p)

	conn, resp := connectThrough(t, proxyURL, "tls.test:443")
	if !strings.HasPrefix(resp, "HTTP/1.1 200") {
		t.Fatalf("CONNECT answer = %q, want the 200 of a reserved tunnel", resp)
	}
	// The upstream sees a connection only once the tunnel carries a byte through it.
	_, _ = io.WriteString(conn, "x")
	if got := waitEvents(t, events, 2); got[0] != "reserve" || got[1] != "dial" {
		t.Fatalf("order = %v, want the reserve before the dial", got)
	}
	_ = conn.Close()
	posted := cp.posted()
	if len(posted) != 1 || posted[0].Cause != reserveCauseTunnel || posted[0].Method != http.MethodConnect || posted[0].Host != "tls.test" || posted[0].Port != 443 || posted[0].Path != "" {
		t.Fatalf("reserve body = %+v", posted)
	}
	var allow *egress.DecisionLog
	for _, d := range awaitDecision(t, p, done) {
		if d.Decision == egress.Allow {
			allow = &d
		}
	}
	if allow == nil || allow.Reservation == nil || *allow.Reservation != posted[0].ID {
		t.Fatalf("tunnel allow row = %+v, want it to name reservation %s", allow, posted[0].ID)
	}
}

// A tunnel the control plane kept no record of is never dialled, and a once approval that opened it is given back.
func TestTunnelRefusedNeverDialsAndRefundsOnce(t *testing.T) {
	events := &reserveEvents{}
	cp := newReserveCP(t, events)
	cp.status.Store(http.StatusServiceUnavailable)
	var dials atomic.Int32
	addr := upstreamThat(t, func(c net.Conn) { dials.Add(1); _, _ = io.Copy(io.Discard, c) })
	id := uuid.New()
	p, _ := onceProxy(t, id, redirectDial(addr))
	p.reserve = cp.reserver(spoolAdmitTimeout)
	proxyURL, done := serveTunnelProxy(t, p)

	conn, resp := connectThrough(t, proxyURL, onceHost+":443")
	_ = conn.Close()
	if !strings.HasPrefix(resp, "HTTP/1.1 503") || !strings.Contains(resp, "Retry-After: 1") || !strings.Contains(resp, reasonAuditUnavailable) {
		t.Fatalf("CONNECT answer = %q, want a 503 with Retry-After and %s", resp, reasonAuditUnavailable)
	}
	rows := awaitDecision(t, p, done)
	if len(rows) != 1 || rows[0].Decision != egress.Deny || rows[0].RuleSource != ruleSourceReserveUnavailable ||
		rows[0].ApprovalID == nil || *rows[0].ApprovalID != id || !strings.HasSuffix(rows[0].Cause, onceRefundNote) {
		t.Fatalf("rows = %+v, want one %s deny naming approval %s as given back", rows, ruleSourceReserveUnavailable, id)
	}
	if got := cp.posted(); len(got) != 1 || got[0].Cause != reserveCauseApproval || got[0].ApprovalID == nil || *got[0].ApprovalID != id {
		t.Fatalf("reserve = %+v, want one approval-caused", got)
	}
	if dials.Load() != 0 {
		t.Fatalf("the destination was dialled %d times", dials.Load())
	}

	// The retry finds the grant: it is released by the same approval, with nothing raised.
	cp.status.Store(http.StatusAccepted)
	conn, resp = connectThrough(t, proxyURL, onceHost+":443")
	_ = conn.Close()
	if !strings.HasPrefix(resp, "HTTP/1.1 200") {
		t.Fatalf("retry CONNECT answer = %q, want 200", resp)
	}
	if rows := awaitDecision(t, p, done); len(rows) == 0 || rows[0].RuleSource != "approval:"+id.String() {
		t.Fatalf("retry rows = %+v, want an allow released by approval %s", rows, id)
	}
}

// A plain request an approval released is reserved, naming the approval.
func TestApprovalReleasedPlainRequestIsReserved(t *testing.T) {
	events := &reserveEvents{}
	cp := newReserveCP(t, events)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { events.add("upstream") }))
	t.Cleanup(upstream.Close)
	id := uuid.New()
	p, _ := onceProxy(t, id, redirectDial(upstreamAddr(upstream)))
	p.reserve = cp.reserver(spoolAdmitTimeout)
	if rec := serve(p, http.MethodGet, "http://"+onceHost+"/read"); rec.Code != http.StatusOK {
		t.Fatalf("status %d body %q", rec.Code, rec.Body.String())
	}
	got := cp.posted()
	if len(got) != 1 || got[0].Cause != reserveCauseApproval || got[0].ApprovalID == nil || *got[0].ApprovalID != id {
		t.Fatalf("reserve = %+v, want one approval-caused naming %s", got, id)
	}
	if ev := events.list(); len(ev) != 2 || ev[0] != "reserve" {
		t.Fatalf("order = %v", ev)
	}
}

// A plain request a once approval released and whose reserve is refused is not sent: its deny row names the
// approval, and the grant is given back once, so the retry goes out on it with nothing raised.
func TestApprovalReleasedPlainRefusedRefundsOnce(t *testing.T) {
	events := &reserveEvents{}
	cp := newReserveCP(t, events)
	cp.status.Store(http.StatusServiceUnavailable)
	var hits atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { hits.Add(1) }))
	t.Cleanup(upstream.Close)
	id := uuid.New()
	p, raises := onceProxy(t, id, redirectDial(upstreamAddr(upstream)))
	p.reserve = cp.reserver(spoolAdmitTimeout)
	buf := p.sink.out.(*bytes.Buffer)
	if rec := serve(p, http.MethodGet, "http://"+onceHost+"/read"); rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("status %d body %q, want 503", rec.Code, rec.Body.String())
	}
	var refused []egress.DecisionLog
	for _, d := range allDecisions(t, buf) {
		if d.RuleSource == ruleSourceReserveUnavailable {
			refused = append(refused, d)
		}
	}
	if len(refused) != 1 || refused[0].ApprovalID == nil || *refused[0].ApprovalID != id || !strings.HasSuffix(refused[0].Cause, onceRefundNote) {
		t.Fatalf("refused rows = %+v, want one naming approval %s as given back", refused, id)
	}
	if hits.Load() != 0 {
		t.Fatalf("the upstream got %d requests, want 0", hits.Load())
	}

	cp.status.Store(http.StatusAccepted)
	buf.Reset()
	if rec := serve(p, http.MethodGet, "http://"+onceHost+"/read"); rec.Code != http.StatusOK {
		t.Fatalf("retry status %d body %q, want 200", rec.Code, rec.Body.String())
	}
	if hits.Load() != 1 || raises.Load() != 0 {
		t.Fatalf("retry: %d upstream requests, %d approvals raised; want 1 and 0", hits.Load(), raises.Load())
	}
	if rows := allDecisions(t, buf); len(rows) == 0 || rows[0].RuleSource != "approval:"+id.String() {
		t.Fatalf("retry rows = %+v, want an allow released by approval %s", rows, id)
	}
}

// A refused exact send closes its body, which gives back the slot it holds: 16 refusals in an outage leave the
// process's cap free.
func TestRefusedExactSendClosesBody(t *testing.T) {
	events := &reserveEvents{}
	p, _, cp, _ := reservingProxy(t, events)
	cp.status.Store(http.StatusServiceUnavailable)
	baseline := len(exactProcessSlots)
	for i := 0; i < 2*cap(exactProcessSlots); i++ {
		release, busy := p.takeExactSlot()
		if busy != nil {
			t.Fatalf("round %d: the slot cap is already full: %+v", i, busy)
		}
		body := newExactBody(context.Background(), []byte("payload"), release)
		ctx := context.WithValue(context.Background(), exactSendKey{}, true)
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://allowed.test/x", body)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := p.roundTripUpstream(req); err == nil || !strings.Contains(err.Error(), "did not keep the audit record") {
			t.Fatalf("round %d: err = %v, want a reserve refusal", i, err)
		}
		if !body.released {
			t.Fatalf("round %d: the refused exact body was left open", i)
		}
	}
	if got := len(exactProcessSlots); got != baseline || len(p.exactSlots) != 0 {
		t.Fatalf("slots held after the refusals: process %d (was %d), proxy %d", got, baseline, len(p.exactSlots))
	}
	if release, busy := p.takeExactSlot(); busy != nil {
		t.Fatalf("a slot cannot be taken after the refusals: %+v", busy)
	} else {
		release()
	}
}

func TestReserveBodyMasked(t *testing.T) {
	key := uuid.New()
	t.Cleanup(func() { procRegistry.Evict(key) })
	const secret = "reserve-path-secret-0042"
	procMaskFor(key, []byte(secret))
	events := &reserveEvents{}
	p, _, cp, _ := reservingProxy(t, events)
	if rec := serve(p, http.MethodPost, "http://allowed.test/tokens/"+secret); rec.Code != http.StatusOK {
		t.Fatalf("status %d", rec.Code)
	}
	if len(cp.raw) != 1 || strings.Contains(cp.raw[0], secret) || !strings.Contains(cp.raw[0], "<secret-hidden>") {
		t.Fatalf("reserve body = %v, want the secret masked", cp.raw)
	}
}

// A long path is cut, so the body stays inside what the control plane takes.
func TestReserveBodyBoundsThePath(t *testing.T) {
	events := &reserveEvents{}
	p, _, cp, _ := reservingProxy(t, events)
	if rec := serve(p, http.MethodPost, "http://allowed.test/"+strings.Repeat("a", 6000)); rec.Code != http.StatusOK {
		t.Fatalf("status %d", rec.Code)
	}
	if got := cp.posted(); len(got) != 1 || len(got[0].Path) != reservePathBytes || len(cp.raw[0]) > 2048 {
		t.Fatalf("path %d bytes, body %d bytes", len(got[0].Path), len(cp.raw[0]))
	}
}

// An encoded question mark in the path stays encoded in the reserve: the control plane refuses a path that holds a
// raw one, and the send must be kept, not retried for ever.
func TestReserveBodyKeepsAnEncodedQuestionMarkEncoded(t *testing.T) {
	events := &reserveEvents{}
	p, _, cp, hits := reservingProxy(t, events)
	if rec := serve(p, http.MethodPost, "http://allowed.test/a%3Fb/c?q=1"); rec.Code != http.StatusOK || hits.Load() != 1 {
		t.Fatalf("status %d, %d sends", rec.Code, hits.Load())
	}
	got := cp.posted()
	if len(got) != 1 || got[0].Path != "/a%3Fb/c" || strings.Contains(got[0].Path, "?") {
		t.Fatalf("reserved paths = %+v, want /a%%3Fb/c with no raw question mark", got)
	}
}

// A must-record send's refusal is answered in the route's own error shape, by every caller of roundTripUpstream
// that answers through failUpstream (the git, PAT and MCP brokers, the API doors, the plain lane) and by the LLM routes.
func TestBrokerRoutesAnswerReserveRefusal(t *testing.T) {
	p := newProxy(Options{RunID: uuid.New(), Policy: CompilePolicy(types.RunPolicySpec{})})
	refusal := &reserveRefusal{cause: reserveCauseCredential}
	for _, c := range []struct {
		name  string
		host  string
		shape errShape
	}{
		{"plain host", "git.example.test", shapePlain},
		{"anthropic route", anthropicHost, shapeAnthropic},
		{"openai route", openaiHost, shapeOpenAI},
	} {
		rec := httptest.NewRecorder()
		p.failUpstream(rec, refusal, &egress.DecisionLog{}, c.host, "upstream error")
		if rec.Code != http.StatusServiceUnavailable || rec.Header().Get("Retry-After") != "1" ||
			rec.Header().Get("X-Should-Retry") != "true" || rec.Header().Get("X-Wardyn-Reason") != reasonAuditUnavailable {
			t.Errorf("%s: status %d headers %v", c.name, rec.Code, rec.Header())
		}
		if c.shape != shapePlain {
			if v := decodeSDK(t, c.shape, rec); !strings.HasPrefix(v.message, "wardyn: "+reasonAuditUnavailable+": ") {
				t.Errorf("%s: message %q", c.name, v.message)
			}
		}
	}
	rec := httptest.NewRecorder()
	p.failUpstream(rec, refusal, nil, "sso.example.amazonaws.com", "aws upstream error")
	if rec.Code != http.StatusServiceUnavailable || rec.Header().Get("X-Wardyn-Reason") != reasonAuditUnavailable {
		t.Errorf("aws host: status %d headers %v", rec.Code, rec.Header())
	}
}

// The brokered LLM route refuses a credentialed send whose record was not kept, in the SDK's shape, with nothing sent.
func TestLLMRouteAnswersReserveRefusal(t *testing.T) {
	events := &reserveEvents{}
	cp := newReserveCP(t, events)
	cp.status.Store(http.StatusServiceUnavailable)
	cu := captureUpstream(t, true, "llm-ok")
	p, buf := newLocalRouteProxy(t, "http://wardynd.test:8080", "RUNTOK", upstreamAddr(cu.srv), anthropicInjector(), testInsecureTLSConfig)
	p.reserve = cp.reserver(spoolAdmitTimeout)
	rec := httptest.NewRecorder()
	p.ServeHTTP(rec, mustLocalReq(t, http.MethodPost, llmAnthropicPrefix+"v1/messages", strings.NewReader("{}")))
	if rec.Code != http.StatusServiceUnavailable || rec.Header().Get("Retry-After") != "1" || rec.Header().Get("X-Wardyn-Reason") != reasonAuditUnavailable {
		t.Fatalf("status %d headers %v body %q", rec.Code, rec.Header(), rec.Body.String())
	}
	if v := decodeSDK(t, shapeAnthropic, rec); !strings.HasPrefix(v.message, "wardyn: "+reasonAuditUnavailable+": ") {
		t.Fatalf("message %q", v.message)
	}
	if cu.reached {
		t.Fatal("the LLM upstream was reached")
	}
	if got := cp.posted(); len(got) != 1 || got[0].Cause != reserveCauseCredential {
		t.Fatalf("reserve = %+v, want one credential-caused", got)
	}
	if d := findDecision(t, buf, ruleSourceReserveUnavailable); d.Decision != egress.Deny {
		t.Fatalf("row = %+v", d)
	}
}

// A proxy's own send is never reserved, however the request was marked.
func TestReserveSkipsAProxyOwnSend(t *testing.T) {
	events := &reserveEvents{}
	p, _, cp, hits := reservingProxy(t, events)
	cp.status.Store(http.StatusServiceUnavailable)
	req, err := http.NewRequestWithContext(context.WithValue(withProxyOwnSend(context.Background()), vettedIPKey{}, "93.184.216.34:80"), http.MethodPost, "http://allowed.test/own", nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := p.roundTripUpstream(req)
	if err != nil {
		t.Fatalf("an own send was refused: %v", err)
	}
	_ = resp.Body.Close()
	if n := len(cp.posted()); n != 0 || hits.Load() != 1 {
		t.Fatalf("%d reserves, %d sends", n, hits.Load())
	}
}

// A send gate (roundTripUpstreamGated, a keyed MCP call's send record) runs after the reserve and before the call
// is stamped or counted as sent: a gate that refuses leaves the call's span unnamed, so it never reads as sent, and
// nothing reaches the upstream.
func TestSendGateRunsAfterReserveBeforeStampAndSent(t *testing.T) {
	events := &reserveEvents{}
	p, _, cp, hits := reservingProxy(t, events)
	call := egress.NewCallSpan(time.Now(), uuid.Nil)
	req, err := http.NewRequestWithContext(context.WithValue(context.Background(), callSpanKey{}, call),
		http.MethodPost, "http://allowed.test/write", strings.NewReader("x"))
	if err != nil {
		t.Fatal(err)
	}
	var atGate []string
	idAtGate := "unset"
	resp, err := p.roundTripUpstreamGated(req, func() bool {
		atGate, idAtGate = events.list(), call.ID()
		return false
	})
	if resp != nil || !errors.Is(err, errSendGated) {
		t.Fatalf("refused gate = %v, %v; want no answer and errSendGated", resp, err)
	}
	if !slices.Equal(atGate, []string{"reserve"}) || len(cp.posted()) != 1 {
		t.Fatalf("events at the gate %v, reserves %d; want the reserve made before the gate", atGate, len(cp.posted()))
	}
	if idAtGate != "" || call.ID() != "" || hits.Load() != 0 {
		t.Fatalf("span id at the gate %q, after %q, upstream hits %d; want the call never stamped, sent or reached",
			idAtGate, call.ID(), hits.Load())
	}
}
