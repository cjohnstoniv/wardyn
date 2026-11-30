// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package proxy

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/egress"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// dawEvaluator is the builtin evaluator until deny reports true, then a deny for every host; err, when set, is
// returned instead of any verdict. It stands in for a live egress edit that lands while a request waits.
type dawEvaluator struct {
	inner builtinEvaluator
	deny  func() bool
	err   error
}

func (e dawEvaluator) Name() string                { return "builtin" }
func (e dawEvaluator) MethodAllowed(m string) bool { return e.inner.MethodAllowed(m) }
func (e dawEvaluator) EvaluateHost(ctx context.Context, req egress.Request) (egress.HostVerdict, error) {
	if e.err != nil {
		return egress.VerdictUnknown, e.err
	}
	if e.deny != nil && e.deny() {
		return egress.VerdictDeny, nil
	}
	return e.inner.EvaluateHost(ctx, req)
}

// dawProxy is a proxy whose evaluator is ev over spec (hrHost allowed), with a decision buffer.
func dawProxy(t *testing.T, spec types.RunPolicySpec, mk func(builtinEvaluator) dawEvaluator) (*Proxy, *bytes.Buffer) {
	t.Helper()
	buf := &bytes.Buffer{}
	spec.AllowedDomains = append(spec.AllowedDomains, hrHost)
	pol := CompilePolicy(spec)
	var ev egress.Evaluator = builtinEvaluator{p: pol}
	if mk != nil {
		ev = mk(builtinEvaluator{p: pol})
	}
	p := newProxy(Options{RunID: uuid.New(), Policy: pol, Evaluator: ev, Resolver: publicResolver{},
		Sink: &decisionSink{out: buf, ch: make(chan queuedDecision, 64)}})
	return p, buf
}

// dawRaised reports that the control plane has been asked at least once: the request has started waiting.
func dawRaised(cp *hcCP) func() bool {
	return func() bool { _, raises, _ := cp.counts(); return raises > 0 }
}

// dawDeniedRows counts the policy:denied rows that name id.
func dawDeniedRows(t *testing.T, buf *bytes.Buffer, id uuid.UUID) int {
	t.Helper()
	n := 0
	for _, d := range hrRows(t, buf) {
		if d.RuleSource == "policy:denied" && d.Decision == egress.Deny && d.ApprovalID != nil && *d.ApprovalID == id {
			n++
		}
	}
	return n
}

// TestDeniedNowVerdicts: deniedNow is true for a host the live list names and for an evaluator error, and
// false for an allowed host and for a deny on another host.
func TestDeniedNowVerdicts(t *testing.T) {
	for _, tc := range []struct {
		name string
		live []string
		err  error
		want bool
	}{
		{"no deny", nil, nil, false},
		{"a live deny on the host", []string{hrHost}, nil, true},
		{"a live deny on another host", []string{"other.example.com"}, nil, false},
		{"the evaluator errors", nil, errors.New("boom"), true},
	} {
		p, _ := dawProxy(t, types.RunPolicySpec{}, func(b builtinEvaluator) dawEvaluator { return dawEvaluator{inner: b, err: tc.err} })
		p.policy.live.set(tc.live)
		req := p.reqOf(httptest.NewRequest("POST", "http://"+hrHost+"/admin", nil), hrHost, 80)
		if got := p.deniedNow(context.Background(), req); got != tc.want {
			t.Errorf("%s: deniedNow = %v, want %v", tc.name, got, tc.want)
		}
	}
}

// TestDeniedNowLaneHold: a lane hold a person approves is refused when the policy denied the host (or the
// verdict could not be read) while it waited, with no allow row and a policy:denied row naming the approval;
// with no deny it goes on.
func TestDeniedNowLaneHold(t *testing.T) {
	for _, tc := range []struct {
		name string
		mode string // "deny", "error" or "" for none
	}{
		{"deny committed before the yes is read", "deny"},
		{"the evaluator errors after the wait", "error"},
		{"no deny", ""},
	} {
		var cp *hcCP
		p, buf := dawProxy(t, types.RunPolicySpec{HostRules: []types.HostRuleSet{hcHoldSet()}}, nil)
		cp = newHCCP(t, p)
		cp.newState = types.ApprovalApproved
		inner := dawEvaluator{inner: builtinEvaluator{p: p.policy}}
		switch tc.mode {
		case "deny":
			inner.deny = dawRaised(cp)
			p.evaluator = inner
		case "error":
			p.evaluator = dawErrAfter{inner, dawRaised(cp)}
		}
		rec, sent := hcSend(p, "POST", "http://"+hrHost+"/admin")
		cp.mu.Lock()
		id := cp.rows[0].id
		cp.mu.Unlock()
		if tc.mode != "" {
			if sent || rec.Code != http.StatusForbidden || rec.Header().Get(egressHeaderStatus) == egressRefusalPending {
				t.Errorf("%s: sent=%v %d %v, want a refusal", tc.name, sent, rec.Code, rec.Header())
			}
			if hcReleases(buf.String()) != 0 || dawDeniedRows(t, buf, id) != 1 {
				t.Errorf("%s: want no release row and one policy:denied row naming the approval:\n%s", tc.name, buf)
			}
			continue
		}
		if !sent || hcReleases(buf.String()) != 1 {
			t.Errorf("%s: sent=%v releases=%d, want it sent once", tc.name, sent, hcReleases(buf.String()))
		}
	}
}

// dawErrAfter errors once after returns true.
type dawErrAfter struct {
	dawEvaluator
	after func() bool
}

func (e dawErrAfter) EvaluateHost(ctx context.Context, req egress.Request) (egress.HostVerdict, error) {
	if e.after() {
		return egress.VerdictUnknown, errors.New("evaluator unavailable")
	}
	return e.dawEvaluator.EvaluateHost(ctx, req)
}

// TestDeniedNowKeptYes: a yes kept for the run does not outlive a deny; a request that reaches it after the
// deny is refused with no new ask, and another host's deny leaves it sent.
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
	cp.mu.Lock()
	id := cp.rows[0].id
	cp.mu.Unlock()
	if sent || rec.Code != http.StatusForbidden || dawDeniedRows(t, buf, id) != 1 {
		t.Fatalf("after the deny: sent=%v %d, want a refusal and one policy:denied row:\n%s", sent, rec.Code, buf)
	}
	if rows, _, _ := cp.counts(); rows != 1 {
		t.Errorf("%d asks, want one: the refusal must not ask again", rows)
	}
}

// TestDeniedNowOnceYesStaysSpent: a once yes the request claimed is spent even though the deny refused the
// request, so the next request asks again.
func TestDeniedNowOnceYesStaysSpent(t *testing.T) {
	var cp *hcCP
	var denying atomic.Bool
	denying.Store(true)
	p, _ := dawProxy(t, types.RunPolicySpec{HostRules: []types.HostRuleSet{hcHoldSet()}}, nil)
	cp = newHCCP(t, p)
	p.evaluator = dawEvaluator{inner: builtinEvaluator{p: p.policy}, deny: func() bool { return denying.Load() && dawRaised(cp)() }}
	cp.newState, cp.newScope = types.ApprovalApproved, types.ScopeOnce
	if _, sent := hcSend(p, "POST", "http://"+hrHost+"/admin"); sent {
		t.Fatal("a once yes sent a request the policy denied")
	}
	denying.Store(false)
	if _, sent := hcSend(p, "POST", "http://"+hrHost+"/admin"); !sent {
		t.Fatal("the next request was refused")
	}
	if rows, _, _ := cp.counts(); rows != 2 {
		t.Errorf("%d asks, want two: the once yes stayed spent", rows)
	}
}

// TestDeniedNowOutboundAdmittedPass: a forward a lane released goes on at the outbound gate only while the
// policy still allows its host; a deny, or an evaluator error, refuses it with a policy:denied row.
func TestDeniedNowOutboundAdmittedPass(t *testing.T) {
	for _, tc := range []struct {
		name string
		live []string
		err  error
		sent bool
	}{
		{"no deny", nil, nil, true},
		{"deny on the host", []string{hrHost}, nil, false},
		{"deny on another host", []string{"other.example.com"}, nil, true},
		{"the evaluator errors", nil, errors.New("boom"), false},
	} {
		p, buf := dawProxy(t, types.RunPolicySpec{HostRules: []types.HostRuleSet{hcHoldSet()}}, func(b builtinEvaluator) dawEvaluator { return dawEvaluator{inner: b, err: tc.err} })
		cp := newHCCP(t, p)
		p.policy.live.set(tc.live)
		admitted, bad := hostCallScopeOf(hrHost, "POST", "/admin")
		if bad != nil {
			t.Fatal(bad.cause)
		}
		req := withHostCallAdmitted(httptest.NewRequest("POST", "http://"+hrHost+"/admin", nil), admitted)
		_, err := p.outboundHostRuleRefused(req)
		var hr *hostRuleRefusal
		if tc.sent {
			if err != nil {
				t.Errorf("%s: err=%v, want it sent", tc.name, err)
			}
		} else if !errors.As(err, &hr) || hr.log.RuleSource != "policy:denied" || hr.log.Decision != egress.Deny {
			t.Errorf("%s: err=%v, want a policy:denied refusal", tc.name, err)
		} else if !strings.Contains(buf.String(), `"rule_source":"policy:denied"`) {
			t.Errorf("%s: no policy:denied row:\n%s", tc.name, buf)
		}
		if rows, _, _ := cp.counts(); rows != 0 {
			t.Errorf("%s: %d asks, want none", tc.name, rows)
		}
	}
}

// TestFirstUseDeniedAfterTheWait: a domain first-use wait_for_review that a person approves is refused
// when the policy denied the host while it waited, with the approval id on the row; with no deny it goes on.
func TestFirstUseDeniedAfterTheWait(t *testing.T) {
	const host = "registry.example.test"
	saved := holdPollInterval
	holdPollInterval = 5 * time.Millisecond
	defer func() { holdPollInterval = saved }()
	for _, deny := range []bool{true, false} {
		var raises, gets atomic.Int32
		cp := approvalCPStub(apState(types.ApprovalApproved), &raises, &gets)
		ap := newApprovalClient(cp.URL, newTokenSource("tok"), uuid.New(), cp.Client())
		pol := CompilePolicy(types.RunPolicySpec{AllowedDomains: []string{"unrelated.test"}, FirstUseApproval: types.FirstUseWaitForReview})
		ev := dawEvaluator{inner: builtinEvaluator{p: pol}, deny: func() bool { return deny && raises.Load() > 0 }}
		p := newProxy(Options{RunID: uuid.New(), Policy: pol, Approval: ap, Evaluator: ev, Resolver: publicResolver{},
			Sink: &decisionSink{out: &bytes.Buffer{}, ch: make(chan queuedDecision, 8)}})
		d, target, log := p.evaluate(context.Background(), host, 443, http.MethodConnect, "")
		cp.Close()
		if deny {
			if d != egress.Deny || target != "" || log == nil || log.RuleSource != "policy:denied" || log.ApprovalID == nil {
				t.Errorf("deny after the wait: %s %q %+v, want egress.Deny policy:denied with the approval id", d, target, log)
			}
			continue
		}
		if d != egress.Allow {
			t.Errorf("no deny: %s %+v, want allow", d, log)
		}
	}
}

// TestDeniedNowTunnelAndDoor: a request inside a terminated tunnel, and a send on an API door's own
// transport, are refused when the policy denied the host while they waited, and reach no host.
func TestDeniedNowTunnelAndDoor(t *testing.T) {
	tu := captureUpstream(t, true, "ok")
	mp, mbuf, caPEM := hrProxy(t, hrOpts{}, tu.srv)
	mp.policy = CompilePolicy(types.RunPolicySpec{AllowedDomains: []string{hrHost}, HostRules: []types.HostRuleSet{hcHoldSet()}})
	mcp := newHCCP(t, mp)
	mcp.newState = types.ApprovalApproved
	mp.evaluator = dawEvaluator{inner: builtinEvaluator{p: mp.policy}, deny: dawRaised(mcp)}
	srv := httptest.NewServer(mp)
	defer srv.Close()
	status, conn, _ := hrConnect(t, srv.URL, "443")
	if status != http.StatusOK {
		t.Fatalf("CONNECT = %d", status)
	}
	if got := hrInner(t, conn, caPEM, "POST", "/admin"); got != http.StatusForbidden || tu.reached {
		t.Errorf("tunnel: %d reached=%v, want 403 before the host", got, tu.reached)
	}
	if hcReleases(mbuf.String()) != 0 || !strings.Contains(mbuf.String(), `"rule_source":"policy:denied"`) {
		t.Errorf("tunnel: want no release row and a policy:denied row:\n%s", mbuf)
	}

	p, _ := dawProxy(t, types.RunPolicySpec{HostRules: []types.HostRuleSet{hcHoldSet()}}, nil)
	cp := newHCCP(t, p)
	cp.newState = types.ApprovalApproved
	p.evaluator = dawEvaluator{inner: builtinEvaluator{p: p.policy}, deny: dawRaised(cp)}
	rt := &hcDoorRT{}
	_, err := p.sendAPIDoor(apiDoor{rt: rt}, httptest.NewRequest("POST", "https://"+hrHost+"/admin", nil))
	var hr *hostRuleRefusal
	if !errors.As(err, &hr) || rt.sent != 0 || hr.log.RuleSource != "policy:denied" {
		t.Errorf("door: err=%v sent=%d, want a policy:denied refusal before the transport", err, rt.sent)
	}
}
