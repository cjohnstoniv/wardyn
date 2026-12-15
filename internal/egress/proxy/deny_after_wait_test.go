// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package proxy

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/egress"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// dawEvaluator is the builtin evaluator until flip reports true, then it answers verdict and err in its place.
// It stands in for a policy whose answer changes while a request waits; the entry-point tests below commit a real
// live-list deny instead (dawAfterRaise).
type dawEvaluator struct {
	inner   builtinEvaluator
	flip    func() bool
	verdict egress.HostVerdict
	err     error
}

func (e dawEvaluator) Name() string                { return "builtin" }
func (e dawEvaluator) MethodAllowed(m string) bool { return e.inner.MethodAllowed(m) }
func (e dawEvaluator) EvaluateHost(ctx context.Context, req egress.Request) (egress.HostVerdict, error) {
	if e.flip != nil && e.flip() {
		return e.verdict, e.err
	}
	return e.inner.EvaluateHost(ctx, req)
}

// dawAnswers is every verdict a re-read can give: what it must do, and the cause the refusal row carries.
var dawAnswers = []struct {
	name    string
	verdict egress.HostVerdict
	err     error
	denied  bool
	cause   string
}{
	{"allow", egress.VerdictAllow, nil, false, ""},
	{"unknown", egress.VerdictUnknown, nil, false, ""},
	{"deny", egress.VerdictDeny, nil, true, waitDeniedCause},
	{"unrecognised", egress.HostVerdict("maybe"), nil, true, waitUnknownCause},
	{"empty", egress.HostVerdict(""), nil, true, waitUnknownCause},
	{"error", egress.VerdictUnknown, errors.New("boom"), true, waitUnreadableCause},
}

// dawProxy is a proxy over spec (hrHost allowed) with a decision buffer; dial, when set, is its dialer.
func dawProxy(t *testing.T, spec types.RunPolicySpec, dial func(context.Context, string, string) (net.Conn, error)) (*Proxy, *bytes.Buffer) {
	t.Helper()
	buf := &bytes.Buffer{}
	spec.AllowedDomains = append(spec.AllowedDomains, hrHost)
	return newProxy(Options{RunID: uuid.New(), Policy: CompilePolicy(spec), Resolver: publicResolver{}, Dial: dial,
		Sink: &decisionSink{out: buf, ch: make(chan queuedDecision, 64)}}), buf
}

// dawWindow gives a hold a window long enough to commit a change while a request waits, and polls fast.
func dawWindow(t *testing.T) {
	t.Helper()
	prevPoll, prevSecond := holdPollInterval, hostCallSecond
	holdPollInterval, hostCallSecond = 2*time.Millisecond, 40*time.Millisecond
	t.Cleanup(func() { holdPollInterval, hostCallSecond = prevPoll, prevSecond })
}

func dawRaised(cp *hcCP) func() bool {
	return func() bool { _, raises, _ := cp.counts(); return raises > 0 }
}

// dawAfterRaise runs then once raised reports true, that is, while the request is waiting for its answer. The
// returned func waits for it to finish. A request that never raises leaves it unrun, and the test's own checks fail.
func dawAfterRaise(raised func() bool, then func()) (join func()) {
	done := make(chan struct{})
	go func() {
		defer close(done)
		for end := time.Now().Add(10 * time.Second); !raised(); time.Sleep(time.Millisecond) {
			if time.Now().After(end) {
				return
			}
		}
		then()
	}()
	return func() { <-done }
}

// dawDenyThenApprove is what a live egress edit and a person's yes do to a waiting request, in that order.
func dawDenyThenApprove(p *Proxy, cp *hcCP, deny bool) func() {
	return dawAfterRaise(dawRaised(cp), func() {
		if deny {
			p.policy.live.set([]string{hrHost})
		}
		cp.decideAll(types.ApprovalApproved)
	})
}

// dawViaProxy sends one plain-HTTP request to target through p's listener and reports the status.
func dawViaProxy(t *testing.T, p *Proxy, method, target string) int {
	t.Helper()
	srv := httptest.NewServer(p)
	defer srv.Close()
	pu, _ := url.Parse(srv.URL)
	client := &http.Client{Transport: &http.Transport{Proxy: http.ProxyURL(pu)}, Timeout: 20 * time.Second}
	req, err := http.NewRequest(method, target, strings.NewReader("{}"))
	if err != nil {
		t.Fatal(err)
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, target, err)
	}
	_ = resp.Body.Close()
	return resp.StatusCode
}

// dawDeniedRows counts the policy:denied rows that name id; withCause counts those carrying cause too.
func dawDeniedRows(t *testing.T, buf fmt.Stringer, id uuid.UUID, cause string) int {
	t.Helper()
	n := 0
	for _, d := range hrRows(t, buf) {
		if d.RuleSource == "policy:denied" && d.Decision == egress.Deny && d.ApprovalID != nil && *d.ApprovalID == id && (cause == "" || d.Cause == cause) {
			n++
		}
	}
	return n
}

func dawFirstRowID(cp *hcCP) uuid.UUID {
	cp.mu.Lock()
	defer cp.mu.Unlock()
	if len(cp.rows) == 0 {
		return uuid.Nil
	}
	return cp.rows[0].id
}

// TestDeniedNowVerdicts: deniedNow is true for a host the live list names and for every verdict but allow and
// unknown (a deny, an unrecognised or empty one, an evaluator error); false for the two it passes and for a deny
// on another host. The cause tells the three kinds of refusal apart.
func TestDeniedNowVerdicts(t *testing.T) {
	for _, tc := range dawAnswers {
		p, _ := dawProxy(t, types.RunPolicySpec{}, nil)
		p.evaluator = dawEvaluator{inner: builtinEvaluator{p: p.policy}, flip: func() bool { return true }, verdict: tc.verdict, err: tc.err}
		req := p.reqOf(httptest.NewRequest("POST", "http://"+hrHost+"/admin", nil), hrHost, 80)
		d := p.denialAfterWait(context.Background(), req)
		if got := d != nil; got != tc.denied || p.deniedNow(context.Background(), req) != tc.denied {
			t.Errorf("%s: denied = %v, want %v", tc.name, got, tc.denied)
		}
		if d != nil && d.cause != tc.cause {
			t.Errorf("%s: cause %q, want %q", tc.name, d.cause, tc.cause)
		}
	}
	for _, tc := range []struct {
		name string
		live []string
		want bool
	}{{"no live deny", nil, false}, {"a live deny on the host", []string{hrHost}, true}, {"a live deny on another host", []string{"other.example.com"}, false}} {
		p, _ := dawProxy(t, types.RunPolicySpec{}, nil)
		p.policy.live.set(tc.live)
		if got := p.deniedNow(context.Background(), p.reqOf(httptest.NewRequest("POST", "http://"+hrHost+"/admin", nil), hrHost, 80)); got != tc.want {
			t.Errorf("%s: deniedNow = %v, want %v", tc.name, got, tc.want)
		}
	}
}

// TestDeniedNowLaneHold (the release path): a lane hold a person approves, with a valid verdict before the
// wait, is refused when the re-read gives a deny, an unrecognised or empty verdict or an error, with no allow row and
// a policy:denied row naming the approval and its cause; an allow or unknown re-read lets it go on.
func TestDeniedNowLaneHold(t *testing.T) {
	for _, tc := range dawAnswers {
		p, buf := dawProxy(t, types.RunPolicySpec{HostRules: []types.HostRuleSet{hcHoldSet()}}, nil)
		cp := newHCCP(t, p)
		cp.newState = types.ApprovalApproved
		p.evaluator = dawEvaluator{inner: builtinEvaluator{p: p.policy}, flip: dawRaised(cp), verdict: tc.verdict, err: tc.err}
		rec, sent := hcSend(p, "POST", "http://"+hrHost+"/admin")
		id := dawFirstRowID(cp)
		if tc.denied {
			if sent || rec.Code != http.StatusForbidden || rec.Header().Get(egressHeaderStatus) == egressRefusalPending {
				t.Errorf("%s: sent=%v %d %v, want a refusal", tc.name, sent, rec.Code, rec.Header())
			}
			if hcReleases(buf.String()) != 0 || dawDeniedRows(t, buf, id, tc.cause) != 1 {
				t.Errorf("%s: want no release row and one policy:denied row naming the approval with cause %q:\n%s", tc.name, tc.cause, buf)
			}
			continue
		}
		if !sent || hcReleases(buf.String()) != 1 {
			t.Errorf("%s: sent=%v releases=%d, want it sent once", tc.name, sent, hcReleases(buf.String()))
		}
	}
}

// TestDeniedNowKeptYes: a yes kept for the run does not outlive a deny; a request that reaches it after the
// deny is refused with no new ask, and a deny on another host leaves it sent.
func TestDeniedNowKeptYes(t *testing.T) {
	p, buf := dawProxy(t, types.RunPolicySpec{HostRules: []types.HostRuleSet{hcHoldSet()}}, nil)
	cp := newHCCP(t, p)
	cp.newState = types.ApprovalApproved
	if _, sent := hcSend(p, "POST", "http://"+hrHost+"/admin"); !sent {
		t.Fatal("approved request refused")
	}
	p.policy.live.set([]string{"other.example.com"})
	if _, sent := hcSend(p, "POST", "http://"+hrHost+"/admin"); !sent {
		t.Fatal("a deny on another host refused the kept yes")
	}
	p.policy.live.set([]string{hrHost})
	rec, sent := hcSend(p, "POST", "http://"+hrHost+"/admin")
	if sent || rec.Code != http.StatusForbidden || dawDeniedRows(t, buf, dawFirstRowID(cp), waitDeniedCause) != 1 {
		t.Fatalf("after the deny: sent=%v %d, want a refusal and one policy:denied row:\n%s", sent, rec.Code, buf)
	}
	if rows, _, _ := cp.counts(); rows != 1 {
		t.Errorf("%d asks, want one: the refusal must not ask again", rows)
	}
}

// TestDeniedNowOnceYesStaysSpent: a once yes the request claimed, with a real live deny committed while it
// waited, is spent even though the deny refused the request, so the next request asks again.
func TestDeniedNowOnceYesStaysSpent(t *testing.T) {
	p, _ := dawProxy(t, types.RunPolicySpec{HostRules: []types.HostRuleSet{hcHoldSet()}}, nil)
	cp := newHCCP(t, p)
	dawWindow(t)
	cp.newScope = types.ScopeOnce
	join := dawDenyThenApprove(p, cp, true)
	_, sent := hcSend(p, "POST", "http://"+hrHost+"/admin")
	join()
	if sent {
		t.Fatal("a once yes sent a request the policy denied")
	}
	p.policy.live.set(nil)
	cp.newState = types.ApprovalApproved
	if _, sent := hcSend(p, "POST", "http://"+hrHost+"/admin"); !sent {
		t.Fatal("the next request was refused")
	}
	if rows, _, _ := cp.counts(); rows != 2 {
		t.Errorf("%d asks, want two: the once yes stayed spent", rows)
	}
}

// TestDeniedNowAdmittedPass (the outbound gate's last look): a forward a lane released goes on only while the
// re-read gives allow or unknown; a live deny, a deny, an unrecognised or empty verdict and an error each refuse it
// with a policy:denied row and its cause, and nothing asks.
func TestDeniedNowAdmittedPass(t *testing.T) {
	for _, tc := range dawAnswers {
		p, buf := dawProxy(t, types.RunPolicySpec{HostRules: []types.HostRuleSet{hcHoldSet()}}, nil)
		cp := newHCCP(t, p)
		p.evaluator = dawEvaluator{inner: builtinEvaluator{p: p.policy}, flip: func() bool { return true }, verdict: tc.verdict, err: tc.err}
		admitted, bad := hostCallScopeOf(hrHost, "POST", "/admin")
		if bad != nil {
			t.Fatal(bad.cause)
		}
		req := withHostCallAdmitted(httptest.NewRequest("POST", "http://"+hrHost+"/admin", nil), admitted)
		_, err := p.outboundHostRuleRefused(req)
		var hr *hostRuleRefusal
		switch {
		case !tc.denied && err != nil:
			t.Errorf("%s: err=%v, want it sent", tc.name, err)
		case tc.denied && (!errors.As(err, &hr) || hr.log.RuleSource != "policy:denied" || hr.log.Decision != egress.Deny || hr.log.Cause != tc.cause):
			t.Errorf("%s: err=%v, want a policy:denied refusal with cause %q", tc.name, err, tc.cause)
		case tc.denied && !strings.Contains(buf.String(), `"rule_source":"policy:denied"`):
			t.Errorf("%s: no policy:denied row:\n%s", tc.name, buf)
		}
		if rows, _, _ := cp.counts(); rows != 0 {
			t.Errorf("%s: %d asks, want none", tc.name, rows)
		}
	}
	for _, tc := range []struct {
		name string
		live []string
		sent bool
	}{{"live deny on the host", []string{hrHost}, false}, {"live deny on another host", []string{"other.example.com"}, true}} {
		p, _ := dawProxy(t, types.RunPolicySpec{HostRules: []types.HostRuleSet{hcHoldSet()}}, nil)
		newHCCP(t, p)
		p.policy.live.set(tc.live)
		admitted, _ := hostCallScopeOf(hrHost, "POST", "/admin")
		_, err := p.outboundHostRuleRefused(withHostCallAdmitted(httptest.NewRequest("POST", "http://"+hrHost+"/admin", nil), admitted))
		if (err == nil) != tc.sent {
			t.Errorf("%s: err=%v, want sent=%v", tc.name, err, tc.sent)
		}
	}
}

// TestDeniedNowPlainLane: a plain-HTTP request through the lane's listener, held, with a real live-list deny
// committed while it waits and then a person's yes, is answered 403 and never reaches the upstream; with no deny
// it reaches the upstream once.
func TestDeniedNowPlainLane(t *testing.T) {
	for _, deny := range []bool{true, false} {
		cu := captureUpstream(t, false, "ok")
		p, buf := dawProxy(t, types.RunPolicySpec{HostRules: []types.HostRuleSet{hcHoldSet()}}, redirectDial(upstreamAddr(cu.srv)))
		cp := newHCCP(t, p)
		dawWindow(t)
		join := dawDenyThenApprove(p, cp, deny)
		status := dawViaProxy(t, p, "POST", "http://"+hrHost+"/admin")
		join()
		if deny {
			if status != http.StatusForbidden || cu.reached || hcReleases(buf.String()) != 0 || dawDeniedRows(t, buf, dawFirstRowID(cp), waitDeniedCause) != 1 {
				t.Errorf("deny: %d reached=%v, want 403, no send, no release row and a policy:denied row:\n%s", status, cu.reached, buf)
			}
			continue
		}
		if status != http.StatusOK || !cu.reached || hcReleases(buf.String()) != 1 {
			t.Errorf("no deny: %d reached=%v, want 200 and one send", status, cu.reached)
		}
	}
}

// TestDeniedNowMITMLane: the same inside a terminated tunnel (the MITM lane).
func TestDeniedNowMITMLane(t *testing.T) {
	for _, deny := range []bool{true, false} {
		tu := captureUpstream(t, true, "ok")
		mp, mbuf, caPEM := hrProxy(t, hrOpts{}, tu.srv)
		mp.policy = CompilePolicy(types.RunPolicySpec{AllowedDomains: []string{hrHost}, HostRules: []types.HostRuleSet{hcHoldSet()}})
		mp.evaluator = builtinEvaluator{p: mp.policy} // the evaluator judges the policy the proxy now holds
		cp := newHCCP(t, mp)
		dawWindow(t)
		srv := httptest.NewServer(mp)
		status, conn, _ := hrConnect(t, srv.URL, "443")
		if status != http.StatusOK {
			t.Fatalf("CONNECT = %d", status)
		}
		join := dawDenyThenApprove(mp, cp, deny)
		got := hrInner(t, conn, caPEM, "POST", "/admin")
		join()
		srv.Close()
		if deny && (got != http.StatusForbidden || tu.reached || hcReleases(mbuf.String()) != 0 || dawDeniedRows(t, mbuf, dawFirstRowID(cp), waitDeniedCause) != 1) {
			t.Errorf("deny: %d reached=%v, want 403, no send and a policy:denied row:\n%s", got, tu.reached, mbuf)
		}
		if !deny && (got != http.StatusOK || !tu.reached) {
			t.Errorf("no deny: %d reached=%v, want 200 and one send", got, tu.reached)
		}
	}
}

// TestDeniedNowBrokeredGate: a brokered git request held at the outbound gate, with a live deny committed while it
// waits, is refused at the gate and never reaches the upstream.
func TestDeniedNowBrokeredGate(t *testing.T) {
	for _, deny := range []bool{true, false} {
		up := newGitBrokerUpstream(t, "gh-inst-token")
		p, buf := newGitBrokerProxy(t, map[string]uuid.UUID{"octocat/hello-world": uuid.New()}, upstreamAddr(up.srv))
		p.policy.hostRules = []types.HostRuleSet{{Rules: []types.HostRule{
			{Host: githubHost, Methods: []string{"GET"}, Paths: []string{"/octocat/hello-world.git"}, Effect: types.HostRuleHold},
			{Host: githubHost, Effect: types.HostRuleAllow},
		}}}
		cp := newHCCP(t, p)
		dawWindow(t)
		join := dawAfterRaise(dawRaised(cp), func() {
			if deny {
				p.policy.live.set([]string{githubHost})
			}
			cp.decideAll(types.ApprovalApproved)
		})
		rec := httptest.NewRecorder()
		p.ServeHTTP(rec, mustLocalReq(t, http.MethodGet, "/wardyn/gh/octocat/hello-world.git/info/refs?service=git-upload-pack", nil))
		join()
		if deny && (rec.Code != http.StatusForbidden || gitHitsOf(up) != 0 || hcReleases(buf.String()) != 0 ||
			dawDeniedRows(t, buf, dawFirstRowID(cp), waitDeniedCause) != 1) {
			t.Errorf("deny: %d upstream hits %d, want 403, no send and a policy:denied row:\n%s", rec.Code, gitHitsOf(up), buf)
		}
		if !deny && (rec.Code != http.StatusOK || gitHitsOf(up) == 0) {
			t.Errorf("no deny: %d upstream hits %d, want 200 at the host", rec.Code, gitHitsOf(up))
		}
	}
}

// TestDeniedNowAPIDoor: a send on an API door's own transport, held, with a live deny committed while it waits, is
// refused with a policy:denied row and the door's transport is never used.
func TestDeniedNowAPIDoor(t *testing.T) {
	for _, deny := range []bool{true, false} {
		p, buf := dawProxy(t, types.RunPolicySpec{HostRules: []types.HostRuleSet{hcHoldSet()}}, nil)
		cp := newHCCP(t, p)
		dawWindow(t)
		rt := &hcDoorRT{}
		join := dawDenyThenApprove(p, cp, deny)
		_, err := p.sendAPIDoor(apiDoor{rt: rt}, httptest.NewRequest("POST", "https://"+hrHost+"/admin", nil))
		join()
		var hr *hostRuleRefusal
		if deny && (!errors.As(err, &hr) || rt.sent != 0 || hr.log.RuleSource != "policy:denied" || dawDeniedRows(t, buf, dawFirstRowID(cp), waitDeniedCause) != 1) {
			t.Errorf("deny: err=%v sent=%d, want a policy:denied refusal before the transport", err, rt.sent)
		}
		if !deny && (err != nil || rt.sent != 1) {
			t.Errorf("no deny: err=%v sent=%d, want it sent once", err, rt.sent)
		}
	}
}

// dawFirstUse is a wait_for_review proxy for hrHost (no standing allow) whose approval the stub answers as state says.
func dawFirstUse(t *testing.T, dial func(context.Context, string, string) (net.Conn, error)) (p *Proxy, state *atomic.Value, raises *atomic.Int32, buf *bytes.Buffer) {
	t.Helper()
	raises = &atomic.Int32{}
	state = apState(types.ApprovalPending)
	cp := approvalCPStub(state, raises, nil)
	t.Cleanup(cp.Close)
	ap := newApprovalClient(cp.URL, newTokenSource("tok"), uuid.New(), cp.Client())
	ap.configureHold(types.FirstUseWaitForReview, 20*time.Second, 8)
	buf = &bytes.Buffer{}
	p = newProxy(Options{RunID: uuid.New(), Approval: ap, Resolver: publicResolver{}, Dial: dial,
		Policy: CompilePolicy(types.RunPolicySpec{AllowedDomains: []string{"unrelated.test"}, FirstUseApproval: types.FirstUseWaitForReview}),
		Sink:   &decisionSink{out: buf, ch: make(chan queuedDecision, 64)}})
	prev := holdPollInterval
	holdPollInterval = 2 * time.Millisecond
	t.Cleanup(func() { holdPollInterval = prev })
	return p, state, raises, buf
}

// TestDeniedNowFirstUseConnect: a first-use CONNECT held for review, with a live deny committed while it waits and
// then a person's yes, is answered 403 and the proxy dials nothing; with no deny it dials once.
func TestDeniedNowFirstUseConnect(t *testing.T) {
	for _, deny := range []bool{true, false} {
		var dials atomic.Int32
		echo := startEcho(t)
		p, state, raises, buf := dawFirstUse(t, func(ctx context.Context, n, _ string) (net.Conn, error) {
			dials.Add(1)
			return redirectDial(echo)(ctx, n, "")
		})
		join := dawAfterRaise(func() bool { return raises.Load() > 0 }, func() {
			if deny {
				p.policy.live.set([]string{hrHost})
			}
			state.Store(types.ApprovalApproved)
		})
		srv := httptest.NewServer(p)
		status, _, _ := hrConnect(t, srv.URL, "443")
		join()
		srv.Close()
		if deny && (status != http.StatusForbidden || dials.Load() != 0 || !strings.Contains(buf.String(), `"rule_source":"policy:denied"`)) {
			t.Errorf("deny: CONNECT %d, %d dials, want 403, no dial and a policy:denied row:\n%s", status, dials.Load(), buf)
		}
		if !deny && (status != http.StatusOK || dials.Load() != 1) {
			t.Errorf("no deny: CONNECT %d, %d dials, want 200 and one dial", status, dials.Load())
		}
	}
}

// TestDeniedNowFirstUsePlain: a first-use plain-HTTP request held for review, with a live deny committed while it
// waits, never reaches the upstream; with no deny it does. The unrecognised and empty verdicts refuse it too.
func TestDeniedNowFirstUsePlain(t *testing.T) {
	for _, tc := range []struct {
		name string
		live bool
		ans  int // index into dawAnswers, or -1
		pass bool
	}{{"live deny", true, -1, false}, {"no change", false, -1, true}, {"deny verdict", false, 2, false},
		{"unrecognised verdict", false, 3, false}, {"empty verdict", false, 4, false}, {"unknown verdict", false, 1, true}} {
		cu := captureUpstream(t, false, "ok")
		p, state, raises, buf := dawFirstUse(t, redirectDial(upstreamAddr(cu.srv)))
		isRaised := func() bool { return raises.Load() > 0 }
		if tc.ans >= 0 {
			a := dawAnswers[tc.ans]
			p.evaluator = dawEvaluator{inner: builtinEvaluator{p: p.policy}, flip: isRaised, verdict: a.verdict, err: a.err}
		}
		join := dawAfterRaise(isRaised, func() {
			if tc.live {
				p.policy.live.set([]string{hrHost})
			}
			state.Store(types.ApprovalApproved)
		})
		status := dawViaProxy(t, p, "GET", "http://"+hrHost+"/x")
		join()
		if tc.pass != (status == http.StatusOK && cu.reached) || (!tc.pass && (status != http.StatusForbidden || cu.reached ||
			!strings.Contains(buf.String(), `"rule_source":"policy:denied"`))) {
			t.Errorf("%s: %d reached=%v, want pass=%v:\n%s", tc.name, status, cu.reached, tc.pass, buf)
		}
	}
}

// TestDeniedNowViaOrgEngine: a request an organisation's engine holds is judged against the engine's own policy
// after the wait: a live deny committed in that policy while it waits refuses it, with the upstream unreached and a
// policy:denied row; and a waiter whose stream ends (an edit releases the engine) sends nothing.
func TestDeniedNowViaOrgEngine(t *testing.T) {
	t.Run("deny in the engine's own policy", func(t *testing.T) {
		org := &fakeOrg{}
		f := viaOrgRuleFixtureWith(t, org, viaOrgHoldRules()...)
		dawWindow(t)
		join := dawAfterRaise(func() bool { org.mu.Lock(); defer org.mu.Unlock(); return org.raised > 0 }, func() {
			f.engine.srv.proxy.policy.live.set([]string{viaOrgHost})
			org.mu.Lock()
			org.pollState = types.ApprovalApproved
			org.mu.Unlock()
		})
		w := f.inject(http.MethodPost, "/v1/messages", nil)
		join()
		hits, _, _ := f.up.seen()
		rows := f.decisions(t)
		if w.Code != http.StatusForbidden || hits != 0 || !strings.Contains(rows, `"rule_source":"policy:denied"`) ||
			strings.Contains(rows, `"rule_source":"`+ruleSourceHostRuleApprovalApproved+`"`) {
			t.Errorf("status %d, upstream hits %d, want 403, no send, a policy:denied row and no release row:\n%s", w.Code, hits, rows)
		}
	})
	t.Run("the stream ends while it waits", func(t *testing.T) {
		org := &fakeOrg{}
		f := viaOrgRuleFixtureWith(t, org, viaOrgHoldRules()...)
		dawWindow(t)
		ctx, end := context.WithCancel(context.Background())
		defer end()
		join := dawAfterRaise(func() bool { org.mu.Lock(); defer org.mu.Unlock(); return org.raised > 0 }, func() {
			end()
			org.mu.Lock()
			org.pollState = types.ApprovalApproved
			org.mu.Unlock()
		})
		r := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader("{}")).WithContext(ctx)
		r.Host = viaOrgHost
		f.engine.ServeInjected(httptest.NewRecorder(), r, viaOrgHost)
		join()
		if hits, _, _ := f.up.seen(); hits != 0 {
			t.Errorf("upstream hits %d after the stream ended, want none", hits)
		}
	})
}
