// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package proxy

import (
	"context"
	"fmt"

	"github.com/cjohnstoniv/wardyn/internal/egress"
	"github.com/cjohnstoniv/wardyn/internal/egress/domainmatch"
	"github.com/cjohnstoniv/wardyn/internal/egress/opa"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// PolicyEvaluatorEnv selects the engine behind egress.Evaluator, read from the proxy's own environment at
// start (runner.ProxySidecarEnvKnobs forwards it): "" or "builtin" keeps the compiled RunPolicySpec, "opa"
// runs the embedded OPA bundle. Any other value stops the proxy starting.
const PolicyEvaluatorEnv = "WARDYN_POLICY_EVALUATOR"

// opaEvaluator is the embedded OPA engine as an egress.Evaluator. OPA decides the host verdict and the method
// only. The live deny list is read first, by the same builtin code, so a live egress edit holds whatever the
// bundle says or fails to say; the port rule, host rules and every other policy read stay on Policy.
type opaEvaluator struct {
	p   *Policy
	eng *opa.Engine
}

func (o opaEvaluator) Name() string { return "opa" }

// PolicyVersion is what decision rows carry: the engine and the bundle it was started with.
func (o opaEvaluator) PolicyVersion() string { return "opa:" + o.eng.Version() }

func (o opaEvaluator) EvaluateHost(ctx context.Context, req egress.Request) (egress.HostVerdict, error) {
	host := domainmatch.CanonHost(req.Host)
	alt := ""
	if ip := nonCanonicalLiteralIP(host); ip != nil {
		alt = ip.String()
	}
	if o.p.live.denies(host, req.Port) || (alt != "" && o.p.live.denies(alt, req.Port)) {
		return egress.VerdictDeny, nil
	}
	return o.eng.Verdict(ctx, opa.Query{Host: host, AltHost: alt, Port: req.Port})
}

func (o opaEvaluator) MethodAllowed(method string) bool { return o.eng.MethodAllowed(method) }

// newOPAEvaluator prepares the embedded bundle over spec, in front of pol's live deny list.
func newOPAEvaluator(pol *Policy, spec types.RunPolicySpec) (egress.Evaluator, error) {
	eng, err := opa.New(spec)
	if err != nil {
		return nil, err
	}
	return opaEvaluator{p: pol, eng: eng}, nil
}

// NewOPAEvaluator returns the OPA egress.Evaluator for spec, so the conformance suite can construct it.
func NewOPAEvaluator(spec types.RunPolicySpec) (egress.Evaluator, error) {
	return newOPAEvaluator(CompilePolicy(spec), spec)
}

// evaluatorFor is the selector: nil for the builtin, which newProxy supplies, else the named engine over the
// compiled policy. An unknown name is an error, never a silent builtin.
func evaluatorFor(name string, pol *Policy, spec types.RunPolicySpec) (egress.Evaluator, error) {
	switch name {
	case "", "builtin":
		return nil, nil
	case "opa":
		return newOPAEvaluator(pol, spec)
	}
	return nil, fmt.Errorf("%s=%q is not builtin or opa", PolicyEvaluatorEnv, name)
}

// policyVersioned is an evaluator that names the bundle it runs; its rows carry the name.
type policyVersioned interface{ PolicyVersion() string }
