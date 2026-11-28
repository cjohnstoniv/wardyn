// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package auditreceipt

import (
	"strings"
	"testing"

	"github.com/cjohnstoniv/wardyn/internal/types"
)

// An action row whose only matching policy row was masked reads masked, never linked: the masked row's
// content is not what the stamp covers. A verified row with the same digest still links.
func TestVerifyBundle_MaskedOnlyCandidateIsNotLinked(t *testing.T) {
	priv, pub := testKey(1)
	spec := types.RunPolicySpec{AllowedDomains: []string{"a.example", "tok-123.example"}}
	d := spec.Digest()
	masked := strings.ReplaceAll(resolveData(t, spec, d), "tok-123", "<secret-hidden>")

	b, _ := policyReceipt(t, priv, masked, d)
	rep := VerifyBundle(b, keysOf(pub))
	if p, _ := policyOf(rep, 1); p.Status != PolicyMasked {
		t.Fatalf("masked resolve row = %+v, want masked", p)
	}
	if p, _ := policyOf(rep, 2); p.Status != PolicyMasked || p.Resolve != 0 {
		t.Fatalf("action row whose only candidate is masked = %+v, want masked with Resolve 0", p)
	}

	// A verified row of the same digest later in the bundle is the one the action row links to.
	b, _ = runReceipt(t, priv,
		[]string{"run.policy.resolve", "run.policy.resolve", "egress.allow"},
		[]string{masked, resolveData(t, spec, d), `{"host": "a.example", "policy_digest": "` + d + `"}`})
	rep = VerifyBundle(b, keysOf(pub))
	if p, _ := policyOf(rep, 3); p.Status != PolicyLinked || p.Resolve != 2 {
		t.Fatalf("action row with a verified candidate = %+v, want linked to seq 2", p)
	}
}
