// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package proxy

import (
	"bytes"
	"context"
	"net"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/egress"
	"github.com/cjohnstoniv/wardyn/internal/egress/opa"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// engineKinds are the two engines every differential test below runs.
var engineKinds = []string{"builtin", "opa"}

// kindEvaluator is the named engine over spec, in front of pol's live list.
func kindEvaluator(t *testing.T, kind string, pol *Policy, spec types.RunPolicySpec) egress.Evaluator {
	t.Helper()
	if kind == "builtin" {
		return builtinEvaluator{p: pol}
	}
	ev, err := newOPAEvaluator(pol, spec)
	if err != nil {
		t.Fatal(err)
	}
	return ev
}

// kindProxy is a proxy over spec (hrHost allowed, as dawProxy has it) running the named engine, with a decision
// buffer; dial, when set, is its dialer.
func kindProxy(t *testing.T, kind string, spec types.RunPolicySpec, dial func(context.Context, string, string) (net.Conn, error)) (*Proxy, *bytes.Buffer) {
	t.Helper()
	buf := &bytes.Buffer{}
	spec.AllowedDomains = append(slices.Clone(spec.AllowedDomains), hrHost)
	pol := CompilePolicy(spec)
	return newProxy(Options{RunID: uuid.New(), Policy: pol, Evaluator: kindEvaluator(t, kind, pol, spec), Resolver: publicResolver{}, Dial: dial,
		Sink: &decisionSink{out: buf, ch: make(chan queuedDecision, 64)}}), buf
}

// differentialSpec holds one entry of each shape the host verdict reads.
var differentialSpec = types.RunPolicySpec{
	AllowedDomains: []string{"plain.example.com", "a.example.com:443", "*.wild.example.com:8443", "*.open.example.org", "denied.example.com", "fe80::1"},
	DeniedDomains:  []string{"denied.example.com", "a.example.com:22", "*.bad.example.com:80", "*.shut.example.org", "93.184.216.34", "10.9.9.9"},
}

// TestOPAEvaluatorMatchesBuiltinPortQualifiedRules: the OPA evaluator's host verdict is the builtin's for every
// entry shape, including a port-qualified allow and deny, a wildcard with a port, an IP literal in a spelling the
// resolver reads as an address (denied only), and a request whose port no entry names.
func TestOPAEvaluatorMatchesBuiltinPortQualifiedRules(t *testing.T) {
	pol := CompilePolicy(differentialSpec)
	builtin, viaOPA := kindEvaluator(t, "builtin", pol, differentialSpec), kindEvaluator(t, "opa", pol, differentialSpec)
	for _, tc := range []struct {
		host string
		port int
		want egress.HostVerdict
	}{
		{"plain.example.com", 1234, egress.VerdictAllow},
		{"PLAIN.example.com.", 80, egress.VerdictAllow},
		{"a.example.com", 443, egress.VerdictAllow},
		{"a.example.com", 80, egress.VerdictUnknown},
		{"a.example.com", 22, egress.VerdictDeny},
		{"x.wild.example.com", 8443, egress.VerdictAllow},
		{"x.wild.example.com", 443, egress.VerdictUnknown},
		{"wild.example.com", 8443, egress.VerdictUnknown},
		{"x.bad.example.com", 80, egress.VerdictDeny},
		{"x.bad.example.com", 443, egress.VerdictUnknown},
		{"x.open.example.org", 9, egress.VerdictAllow},
		{"x.shut.example.org", 443, egress.VerdictDeny},
		{"denied.example.com", 443, egress.VerdictDeny},
		{"93.184.216.34", 443, egress.VerdictDeny},
		{"::ffff:93.184.216.34", 443, egress.VerdictDeny},
		{"1572395042", 443, egress.VerdictDeny},         // decimal spelling of 93.184.216.34
		{"0x5db8d822", 443, egress.VerdictDeny},         // hex spelling of it
		{"0135.0270.0330.042", 443, egress.VerdictDeny}, // octal spelling of it
		{"fe80::1", 443, egress.VerdictAllow},
		{"fe80::1%eth0", 443, egress.VerdictUnknown}, // a zone spelling never inherits an allow
		{"unlisted.example.net", 443, egress.VerdictUnknown},
	} {
		req := egress.Request{Host: tc.host, Port: tc.port}
		b, berr := builtin.EvaluateHost(context.Background(), req)
		o, oerr := viaOPA.EvaluateHost(context.Background(), req)
		if berr != nil || oerr != nil {
			t.Fatalf("%s:%d: errors builtin=%v opa=%v", tc.host, tc.port, berr, oerr)
		}
		if b != tc.want || o != tc.want {
			t.Errorf("%s:%d: builtin %q opa %q, want %q", tc.host, tc.port, b, o, tc.want)
		}
	}
}

// TestOPAEvaluatorMatchesBuiltinThroughProxy: the same policy, asked through evaluate, gives the same decision and
// rule source on both engines, the method restriction and allow-all included.
func TestOPAEvaluatorMatchesBuiltinThroughProxy(t *testing.T) {
	for _, spec := range []types.RunPolicySpec{
		differentialSpec,
		{AllowedDomains: []string{"a.example.com:443"}, AllowedMethods: []string{"get"}},
		{AllowAllEgress: true, DeniedDomains: []string{"a.example.com:22", "*.bad.example.com"}},
	} {
		type outcome struct {
			d      egress.Decision
			source string
		}
		got := map[string][]outcome{}
		for _, kind := range engineKinds {
			p, _ := kindProxy(t, kind, spec, nil)
			for _, tc := range []struct {
				host   string
				port   int
				method string
			}{
				{"a.example.com", 443, http.MethodConnect}, {"a.example.com", 80, http.MethodConnect}, {"a.example.com", 22, http.MethodConnect},
				{"a.example.com", 443, http.MethodGet}, {"a.example.com", 443, http.MethodPost}, {"x.bad.example.com", 443, http.MethodConnect},
				{"x.wild.example.com", 8443, http.MethodConnect}, {"x.wild.example.com", 443, http.MethodConnect}, {"plain.example.com", 4000, http.MethodGet},
				{"93.184.216.34", 443, http.MethodConnect}, {"elsewhere.example.net", 443, http.MethodConnect},
			} {
				d, _, log := p.evaluate(context.Background(), tc.host, tc.port, tc.method, "")
				got[kind] = append(got[kind], outcome{d, decisionReason(log)})
			}
		}
		for i := range got["builtin"] {
			if got["builtin"][i] != got["opa"][i] {
				t.Errorf("spec %+v, request %d: builtin %+v, opa %+v", spec, i, got["builtin"][i], got["opa"][i])
			}
		}
	}
}

// TestOPALiveDenyWhileApprovalPending: a live egress deny committed while a request waits on a person is
// enforced on both engines (the OPA bundle allows the host and has no live list of its own), the request never
// reaches the upstream, and without the deny it does. The rows of the OPA proxy carry the bundle's version; the
// builtin's carry none.
func TestOPALiveDenyWhileApprovalPending(t *testing.T) {
	for _, kind := range engineKinds {
		for _, deny := range []bool{true, false} {
			cu := captureUpstream(t, false, "ok")
			p, buf := kindProxy(t, kind, types.RunPolicySpec{HostRules: []types.HostRuleSet{hcHoldSet()}}, redirectDial(upstreamAddr(cu.srv)))
			cp := newHCCP(t, p)
			dawWindow(t)
			join := dawDenyThenApprove(p, cp, deny)
			status := dawViaProxy(t, p, "POST", "http://"+hrHost+"/admin")
			join()
			if deny && (status != http.StatusForbidden || cu.reached || dawDeniedRows(t, buf, dawFirstRowID(cp), waitDeniedCause) != 1) {
				t.Errorf("%s deny: %d reached=%v, want 403, no send and a policy:denied row:\n%s", kind, status, cu.reached, buf)
			}
			if !deny && (status != http.StatusOK || !cu.reached) {
				t.Errorf("%s no deny: %d reached=%v, want 200 and one send", kind, status, cu.reached)
			}
			rows := hrRows(t, buf)
			if len(rows) == 0 {
				t.Fatalf("%s: no decision rows", kind)
			}
			for _, r := range rows {
				if want := map[string]bool{"opa": true, "builtin": false}[kind]; (r.PolicyVersion != "") != want {
					t.Errorf("%s: row %s has policy_version %q", kind, r.RuleSource, r.PolicyVersion)
				}
			}
		}
	}
}

// TestOPALiveDenyBeatsAnEvaluationFailure: the live list is read before the bundle, so a deny the live list holds
// stays a deny, not an evaluator error, when the bundle cannot answer.
func TestOPALiveDenyBeatsAnEvaluationFailure(t *testing.T) {
	spec := types.RunPolicySpec{AllowAllEgress: true}
	pol := CompilePolicy(spec)
	eng, err := opa.NewWithModule(spec, brokenBundle("undefined"))
	if err != nil {
		t.Fatal(err)
	}
	ev := opaEvaluator{p: pol, eng: eng}
	pol.live.set([]string{"example.com"})
	if v, err := ev.EvaluateHost(context.Background(), egress.Request{Host: "Example.com.", Port: 443}); v != egress.VerdictDeny || err != nil {
		t.Fatalf("live-denied host = %q, %v; want deny, nil", v, err)
	}
	if _, err := ev.EvaluateHost(context.Background(), egress.Request{Host: "other.example.net", Port: 443}); err == nil {
		t.Fatal("an unanswerable bundle gave a verdict for a host the live list does not name")
	}
}

// brokenBundle is a bundle whose verdict is undefined, or whose evaluation fails.
func brokenBundle(kind string) string {
	head := "package wardyn.egress\nbundle_version := \"test/1\"\ndefault method_allowed := true\n"
	if kind == "undefined" {
		return head + "verdict := \"allow\" if { input.host == \"never.example\" }\n"
	}
	return head + "verdict := \"allow\" if { 1 / to_number(input.port - input.port) > 0 }\n"
}

// TestOPAUndefinedErrorAndCancelledAreDenied: an evaluation the bundle leaves undefined, one that fails and one
// whose context is cancelled are each a deny under policy:evaluator-error, under an allow-all policy so that only
// the failure can have denied, and a request that waited on a person is refused for the same cause.
func TestOPAUndefinedErrorAndCancelledAreDenied(t *testing.T) {
	spec := types.RunPolicySpec{AllowAllEgress: true}
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	for _, tc := range []struct {
		name   string
		bundle string
		ctx    context.Context
	}{
		{"undefined", "undefined", context.Background()},
		{"error", "error", context.Background()},
		{"cancelled", "", cancelled},
	} {
		pol := CompilePolicy(spec)
		var ev egress.Evaluator
		if tc.bundle == "" {
			ev = kindEvaluator(t, "opa", pol, spec)
		} else {
			eng, err := opa.NewWithModule(spec, brokenBundle(tc.bundle))
			if err != nil {
				t.Fatal(err)
			}
			ev = opaEvaluator{p: pol, eng: eng}
		}
		p := newProxy(Options{RunID: uuid.New(), Policy: pol, Evaluator: ev, Resolver: publicResolver{},
			Sink: &decisionSink{out: &bytes.Buffer{}, ch: make(chan queuedDecision, 8)}})
		d, target, log := p.evaluate(tc.ctx, "example.com", 443, http.MethodConnect, "")
		if d != egress.Deny || target != "" || decisionReason(log) != "policy:evaluator-error" {
			t.Errorf("%s: %v target %q reason %q, want deny, no target, policy:evaluator-error", tc.name, d, target, decisionReason(log))
		}
		req := egress.Request{Host: "example.com", Port: 443}
		if w := p.denialAfterWait(tc.ctx, req); w == nil || w.cause != waitUnreadableCause {
			t.Errorf("%s: a request that waited was not refused as unreadable: %+v", tc.name, w)
		}
	}
	// The control: the same allow-all policy on the real bundle allows the host.
	p, _ := kindProxy(t, "opa", spec, nil)
	if d, _, log := p.evaluate(context.Background(), "example.com", 443, http.MethodConnect, ""); d != egress.Allow {
		t.Fatalf("control: %v (%s), want allow", d, decisionReason(log))
	}
}

// TestPolicyEvaluatorSelector: unset and builtin leave the builtin in place, opa selects the embedded engine, and
// any other value is an error rather than a silent builtin.
func TestPolicyEvaluatorSelector(t *testing.T) {
	spec := types.RunPolicySpec{AllowedDomains: []string{"a.example.com"}}
	pol := CompilePolicy(spec)
	for _, name := range []string{"", "builtin"} {
		if ev, err := evaluatorFor(name, pol, spec); ev != nil || err != nil {
			t.Errorf("%q: %v, %v; want the builtin default (nil, nil)", name, ev, err)
		}
	}
	ev, err := evaluatorFor("opa", pol, spec)
	if err != nil || ev.Name() != "opa" {
		t.Fatalf("opa: %v, %v", ev, err)
	}
	if v, ok := ev.(policyVersioned); !ok || !strings.HasPrefix(v.PolicyVersion(), "opa:wardyn-egress/") {
		t.Errorf("opa evaluator version = %v", ev)
	}
	for _, name := range []string{"OPA", "cedar", " opa"} {
		if ev, err := evaluatorFor(name, pol, spec); err == nil || ev != nil {
			t.Errorf("%q selected %v, want an error", name, ev)
		}
	}
}
