// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package proxy

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/egress"
	"github.com/cjohnstoniv/wardyn/internal/runnerspool"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

func candidateConfig(list ...string) *EgressCandidateConfig {
	return &EgressCandidateConfig{Revision: egress.ListRevision(list), AllowedDomains: list}
}

// newCandidateProxy is newTestProxy with a candidate allowlist set the way NewServer sets it.
func newCandidateProxy(t *testing.T, spec types.RunPolicySpec, c *EgressCandidateConfig, ap *approvalClient) (*Proxy, *bytes.Buffer) {
	t.Helper()
	p, buf := newTestProxy(t, spec, "127.0.0.1:1", ap, nil)
	p.setCandidate(c)
	return p, buf
}

// emitted decodes every decision row the sink wrote to its buffer.
func emitted(t *testing.T, buf fmt.Stringer) []egress.DecisionLog {
	t.Helper()
	var out []egress.DecisionLog
	for _, l := range strings.Split(strings.TrimSpace(buf.String()), "\n") {
		if l == "" {
			continue
		}
		var dl egress.DecisionLog
		if err := json.Unmarshal([]byte(l), &dl); err != nil {
			t.Fatalf("decode %q: %v", l, err)
		}
		out = append(out, dl)
	}
	return out
}

// (a) Under allow_all, the candidate's own matcher decides listed or would_deny: bare, wildcard and port entries.
func TestCandidateVerdictsUnderAllowAll(t *testing.T) {
	cfg := candidateConfig("a.example", "*.b.example", "c.example:8443")
	p, buf := newCandidateProxy(t, types.RunPolicySpec{AllowAllEgress: true}, cfg, nil)
	for _, c := range []struct {
		host string
		port int
		want string
	}{
		{"a.example", 443, egress.CandidateListed},
		{"x.b.example", 443, egress.CandidateListed},
		{"c.example", 8443, egress.CandidateListed},
		{"c.example", 443, egress.CandidateWouldDeny},
		{"d.example", 443, egress.CandidateWouldDeny},
	} {
		dec, _, log := p.evaluate(context.Background(), c.host, c.port, http.MethodConnect, "")
		if dec != egress.Allow {
			t.Fatalf("%s:%d: candidate changed the decision to %q", c.host, c.port, dec)
		}
		if log.Candidate == nil || log.Candidate.Verdict != c.want || log.Candidate.Rev != cfg.Revision {
			t.Errorf("%s:%d: candidate %+v, want verdict %q rev %q", c.host, c.port, log.Candidate, c.want, cfg.Revision)
		}
		p.sink.emit(*log)
	}
	for _, dl := range emitted(t, buf) {
		if dl.Candidate == nil || dl.Candidate.Verdict == egress.CandidateBrokered {
			t.Errorf("a host-checked row reached the sink as %+v; the sink must not overwrite it", dl.Candidate)
		}
	}
}

// (a2) A broker's allow, through its own emit function, reaches the sink as brokered with the revision.
func TestCandidateBrokeredAllowsAreStampedAtTheSink(t *testing.T) {
	cfg := candidateConfig("a.example")
	p, buf := newCandidateProxy(t, types.RunPolicySpec{AllowAllEgress: true}, cfg, nil)
	r := httptest.NewRequest(http.MethodPost, "https://api.model.example/v1/messages", nil)
	p.emitLLMDecision(r, "api.model.example", 443, egress.Allow, ruleSourceLLM, nil)
	p.emitDialledAllow(decisionLog(p.reqOf(r, "github.com", 443), egress.Allow, "git:broker"), "github.com")
	rows := emitted(t, buf)
	if len(rows) != 2 {
		t.Fatalf("%d rows, want 2", len(rows))
	}
	for _, dl := range rows {
		if dl.Candidate == nil || dl.Candidate.Verdict != egress.CandidateBrokered || dl.Candidate.Rev != cfg.Revision {
			t.Errorf("%s: candidate %+v, want brokered at %s", dl.RuleSource, dl.Candidate, cfg.Revision)
		}
	}
}

// (b) An empty candidate allows nothing: every host-checked allow reads would_deny, brokered rows stay brokered.
func TestCandidateEmptyListDeniesEverythingHostChecked(t *testing.T) {
	cfg := candidateConfig()
	p, buf := newCandidateProxy(t, types.RunPolicySpec{AllowAllEgress: true}, cfg, nil)
	dec, _, log := p.evaluate(context.Background(), "any.example", 443, http.MethodConnect, "")
	if dec != egress.Allow || log.Candidate == nil || log.Candidate.Verdict != egress.CandidateWouldDeny {
		t.Fatalf("host-checked allow under [] = %q %+v, want allow and would_deny", dec, log.Candidate)
	}
	r := httptest.NewRequest(http.MethodPost, "https://api.model.example/v1/messages", nil)
	p.emitLLMDecision(r, "api.model.example", 443, egress.Allow, ruleSourceLLM, nil)
	rows := emitted(t, buf)
	if len(rows) != 1 || rows[0].Candidate == nil || rows[0].Candidate.Verdict != egress.CandidateBrokered {
		t.Fatalf("brokered row under [] = %+v", rows)
	}
}

// (c) Control: without a candidate no row has the key.
func TestCandidateAbsentWithoutConfig(t *testing.T) {
	p, buf := newCandidateProxy(t, types.RunPolicySpec{AllowAllEgress: true}, nil, nil)
	_, _, log := p.evaluate(context.Background(), "a.example", 443, http.MethodConnect, "")
	p.sink.emit(*log)
	r := httptest.NewRequest(http.MethodPost, "https://api.model.example/v1/messages", nil)
	p.emitLLMDecision(r, "api.model.example", 443, egress.Allow, ruleSourceLLM, nil)
	if strings.Contains(buf.String(), `"candidate"`) {
		t.Fatalf("a run with no candidate wrote a candidate key: %s", buf.String())
	}
}

// (d) Control: a policy deny, a first-use hold, an answered DNS query and the upstream proxy hop's start-up row
// carry no candidate under a candidate, on whichever sink the hop's row is written.
func TestCandidateAbsentOnDenyHoldAndDNS(t *testing.T) {
	cfg := candidateConfig("a.example")
	p, buf := newCandidateProxy(t, types.RunPolicySpec{AllowedDomains: []string{"a.example"}, DeniedDomains: []string{"bad.example"},
		FirstUseApproval: types.FirstUseAlwaysDeny}, cfg, nil)
	dec, _, log := p.evaluate(context.Background(), "bad.example", 443, http.MethodConnect, "")
	if dec != egress.Deny {
		t.Fatalf("decision %q, want deny", dec)
	}
	p.sink.emit(*log)
	pending := decisionLog(egress.Request{RunID: p.runID, Host: "new.example", Port: 443, Time: time.Now()}, egress.Pending, "approval:pending")
	p.sink.emit(pending)
	dns := decisionLog(egress.Request{RunID: p.runID, Host: "a.example", Time: time.Now()}, egress.Allow, "dns:"+dnsAnswered)
	dns.DNS = &egress.DNSQuery{Name: "a.example"}
	p.sink.emit(dns)
	hop := decisionLog(egress.Request{RunID: p.runID, Host: "corp-proxy.example", Port: 3128, Method: http.MethodConnect, Time: time.Now()},
		egress.Allow, egress.RuleSourceUpstreamProxy)
	p.sink.emit(hop)
	rows := emitted(t, buf)
	if len(rows) != 4 {
		t.Fatalf("%d rows, want 4", len(rows))
	}
	for _, dl := range rows {
		if dl.Candidate != nil {
			t.Errorf("%s %s carries candidate %+v", dl.Decision, dl.RuleSource, dl.Candidate)
		}
	}
	if strings.Contains(buf.String(), `"candidate"`) {
		t.Fatalf("a refusal, a hold, a DNS row or the hop's row wrote a candidate key: %s", buf.String())
	}
}

// (e) An allow an approval released is checked against the candidate like any other host-checked allow.
func TestCandidateOnApprovalReleasedAllow(t *testing.T) {
	cp := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { http.Error(w, "unexpected", http.StatusTeapot) }))
	defer cp.Close()
	ap := newApprovalClient(cp.URL, newTokenSource("tok"), uuid.New(), cp.Client())
	ap.mu.Lock()
	for _, h := range []string{"listed.example", "unlisted.example"} {
		ap.hosts[h] = &hostApproval{state: apApproved, approvalID: uuid.New(), lastPoll: time.Now()}
	}
	ap.mu.Unlock()
	cfg := candidateConfig("listed.example")
	p, _ := newCandidateProxy(t, types.RunPolicySpec{FirstUseApproval: types.FirstUseDenyWithReview}, cfg, ap)
	for host, want := range map[string]string{"listed.example": egress.CandidateListed, "unlisted.example": egress.CandidateWouldDeny} {
		dec, _, log := p.evaluate(context.Background(), host, 443, http.MethodConnect, "")
		if dec != egress.Allow || !strings.HasPrefix(log.RuleSource, "approval:") {
			t.Fatalf("%s: %q %q, want an approval-released allow", host, dec, log.RuleSource)
		}
		if log.Candidate == nil || log.Candidate.Verdict != want {
			t.Errorf("%s: candidate %+v, want %s", host, log.Candidate, want)
		}
	}
}

// (e) A request a host rule held after the host check allowed it, then released by an approval, writes an allow
// row carrying the host's verdict, listed or would_deny, never brokered.
func TestCandidateOnHostRuleReleasedAllow(t *testing.T) {
	p, buf := newCandidateProxy(t, types.RunPolicySpec{AllowAllEgress: true}, candidateConfig("listed.example"), nil)
	for host, want := range map[string]string{"listed.example": egress.CandidateListed, "unlisted.example": egress.CandidateWouldDeny} {
		buf.Reset()
		r := httptest.NewRequest(http.MethodGet, "http://"+host+"/x", nil)
		if ok, _ := p.releaseHostCall(r, host, 80, uuid.New()); !ok {
			t.Fatalf("%s: the release was refused", host)
		}
		rows := emitted(t, buf)
		if len(rows) != 1 || rows[0].RuleSource != ruleSourceHostRuleApprovalApproved || rows[0].Candidate == nil || rows[0].Candidate.Verdict != want {
			t.Errorf("%s: rows %+v, want one approval allow labelled %s", host, rows, want)
		}
	}
}

// (f) Config load refuses a revision that is not its list's, an entry nothing can match, and an MCP sandbox config
// carrying the key.
func TestConfigEgressCandidateValidated(t *testing.T) {
	base := `{"run_id":"5f1d0c2e-0000-4000-8000-0000000005a1","control_plane_url":"http://127.0.0.1:9","run_token":"t","policy":{"allowed_domains":["a.test"]}`
	good := egress.ListRevision([]string{"a.example"})
	for name, c := range map[string]struct {
		cand string
		ok   bool
	}{
		"matching revision": {`{"revision":"` + good + `","allowed_domains":["a.example"]}`, true},
		"empty list":        {`{"revision":"` + egress.ListRevision(nil) + `","allowed_domains":[]}`, true},
		"revision mismatch": {`{"revision":"sha256:00","allowed_domains":["a.example"]}`, false},
		"invalid entry":     {`{"revision":"` + egress.ListRevision([]string{"oidc.*.example.com"}) + `","allowed_domains":["oidc.*.example.com"]}`, false},
		"unknown field":     {`{"revision":"` + good + `","allowed_domains":["a.example"],"x":1}`, false},
		"missing revision":  {`{"allowed_domains":["a.example"]}`, false},
	} {
		_, err := LoadConfigBytes([]byte(base + `,"egress_candidate":` + c.cand + `}`))
		if (err == nil) != c.ok {
			t.Errorf("%s: err %v, want ok=%v", name, err, c.ok)
		}
	}
	over := make([]string, types.MaxAllowedDomainsPerSpec+1)
	for i := range over {
		over[i] = "h" + strings.Repeat("a", i%5) + string(rune('a'+i%26)) + ".example"
	}
	b, _ := json.Marshal(EgressCandidateConfig{Revision: egress.ListRevision(over), AllowedDomains: over})
	if _, err := LoadConfigBytes([]byte(base + `,"egress_candidate":` + string(b) + `}`)); err == nil {
		t.Error("a candidate over the entry limit loaded")
	}
	mc := mcpSandboxConfig()
	mc.EgressCandidate = candidateConfig("a.example")
	if err := mc.validateMCPSandboxConfig(); err == nil || !strings.Contains(err.Error(), "egress_candidate") {
		t.Errorf("an MCP sandbox config carrying egress_candidate: err %v, want it refused by its key", err)
	}
}

// (g) A spool record whose decision carries a candidate round-trips with its hash valid.
func TestCandidateSurvivesSpoolRecordRoundTrip(t *testing.T) {
	id := uuid.New()
	dir := filepath.Join(t.TempDir(), "spool")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	spool, err := runnerspool.Open(dir, id)
	if err != nil {
		t.Fatal(err)
	}
	defer spool.Close()
	dl := decisionLog(egress.Request{RunID: id, Host: "a.example", Port: 443, Time: time.Now()}, egress.Allow, egress.RuleSourcePolicyAllowed)
	dl.Candidate = &egress.CandidateVerdict{Rev: egress.ListRevision([]string{"a.example"}), Verdict: egress.CandidateListed}
	if err := spool.Append(context.Background(), dl); err != nil {
		t.Fatal(err)
	}
	rows, err := spool.After(context.Background(), 0, 10)
	if err != nil || len(rows) != 1 {
		t.Fatalf("rows %d err %v", len(rows), err)
	}
	b, err := json.Marshal(rows[0])
	if err != nil {
		t.Fatal(err)
	}
	var back runnerspool.Record
	if err := json.Unmarshal(b, &back); err != nil {
		t.Fatal(err)
	}
	if !back.ValidHash() || back.Decision.Candidate == nil || *back.Decision.Candidate != *dl.Candidate {
		t.Fatalf("round trip: valid=%v candidate=%+v", back.ValidHash(), back.Decision.Candidate)
	}
}
