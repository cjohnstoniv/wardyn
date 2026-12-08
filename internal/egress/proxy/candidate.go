// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package proxy

import (
	"fmt"

	"github.com/cjohnstoniv/wardyn/internal/egress"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// EgressCandidateConfig is a unit's candidate allowlist: the entries, and the revision the control plane named
// them by (egress.ListRevision). A run carrying one checks each allowed request against the list and labels the
// row; the list decides nothing.
type EgressCandidateConfig struct {
	Revision       string   `json:"revision"`
	AllowedDomains []string `json:"allowed_domains"`
}

// validate refuses a candidate whose revision is not its list's, one with an entry no request can match, and one
// over the length the policy's own allowlist is held to. A nil candidate is valid: the run has none.
func (c *EgressCandidateConfig) validate() error {
	if c == nil {
		return nil
	}
	if len(c.AllowedDomains) > types.MaxAllowedDomainsPerSpec {
		return fmt.Errorf("config: egress_candidate carries %d entries; the limit is %d", len(c.AllowedDomains), types.MaxAllowedDomainsPerSpec)
	}
	if want := egress.ListRevision(c.AllowedDomains); c.Revision != want {
		return fmt.Errorf("config: egress_candidate revision %q is not the revision of its list (%s)", c.Revision, want)
	}
	for i, d := range c.AllowedDomains {
		if err := ValidDomainEntry(d); err != nil {
			return fmt.Errorf("config: egress_candidate.allowed_domains[%d]: %w", i, err)
		}
	}
	return nil
}

// candidate is the compiled list of a run's candidate allowlist, matched by the proxy's own matcher.
type candidate struct {
	rev    string
	policy *Policy
}

// setCandidate compiles the run's candidate once, at config load, and tells the sink its revision. A nil
// candidate leaves the proxy as it was: no row carries a verdict.
func (p *Proxy) setCandidate(c *EgressCandidateConfig) {
	if c == nil {
		return
	}
	p.candidate = &candidate{rev: c.Revision, policy: CompilePolicy(types.RunPolicySpec{AllowedDomains: c.AllowedDomains})}
	if p.sink != nil {
		p.sink.candidateRev = c.Revision
	}
}

// markCandidate labels an allow the host check decided with the candidate's verdict, listed or would_deny.
// A candidate labels an allow and never changes the verdict.
func (p *Proxy) markCandidate(log *egress.DecisionLog, host string, port int) {
	if p.candidate == nil {
		return
	}
	verdict := egress.CandidateWouldDeny
	if p.candidate.policy.evalHost(host, port) == hostAllow {
		verdict = egress.CandidateListed
	}
	log.Candidate = &egress.CandidateVerdict{Rev: p.candidate.rev, Verdict: verdict}
}

// stampPolicyVersion names the engine and bundle a proxy running OPA was started with on every egress decision
// row it writes, whichever layer decided the row, at the one sink every row passes. A DNS query, a model usage
// row, a call-end record and the upstream proxy hop's start-up row are not egress decisions, so they carry none.
func (s *decisionSink) stampPolicyVersion(log *egress.DecisionLog) {
	if s.policyVersion == "" || !s.takesV3() || log.PolicyVersion != "" || log.DNS != nil || log.Usage != nil || log.Call != nil || log.GitTransfer != nil ||
		log.RuleSource == egress.RuleSourceUpstreamProxy {
		return
	}
	log.PolicyVersion = s.policyVersion
}

// stampCandidate labels an allow no host check decided (a broker's) as brokered, at the one sink every row
// passes. A candidate labels an allow and never changes the verdict. A DNS query, a model usage row, a git transfer row and the
// upstream proxy hop's start-up row are not egress decisions, so they carry no verdict.
func (s *decisionSink) stampCandidate(log *egress.DecisionLog) {
	if s.candidateRev == "" || log.Decision != egress.Allow || log.Candidate != nil || log.DNS != nil || log.Usage != nil || log.GitTransfer != nil ||
		log.RuleSource == egress.RuleSourceUpstreamProxy {
		return
	}
	log.Candidate = &egress.CandidateVerdict{Rev: s.candidateRev, Verdict: egress.CandidateBrokered}
}
