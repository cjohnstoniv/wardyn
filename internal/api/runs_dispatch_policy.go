// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"fmt"

	"github.com/cjohnstoniv/wardyn/internal/types"
)

// runUnattended reports whether nobody drives the run and its policy has review paths: the one case a
// push held for review is refused instead. It is a function to keep dispatchRun under its complexity limit.
func runUnattended(p dispatchParams, policy types.RunPolicySpec) bool {
	return !p.Interactive && pushReviewRules(policy, p.PushRuleSets)
}

// auditablePolicy returns a Clone of policy safe to write to the append-only
// audit log: LLMInspection.WorkspaceSecretValues (the real resolved corpus, whose
// own doc comment says NEVER logged) is replaced by a redacted count.
// Grant scopes are recorded whole, a `shared` grant's secret name included:
// the security tier reads this row, on the audit feed and as the run's policy
// view and its export. A run's owner is served it without that name
// (sharedRefs on the audit reads, redactSpecForUser on the policy view).
// The caller's live policy is never mutated.
func auditablePolicy(policy types.RunPolicySpec) types.RunPolicySpec {
	out := policy.Clone()
	if out.LLMInspection != nil && len(out.LLMInspection.WorkspaceSecretValues) > 0 {
		out.LLMInspection.WorkspaceSecretValues = []string{
			fmt.Sprintf("<%d value(s) redacted>", len(out.LLMInspection.WorkspaceSecretValues)),
		}
	}
	return out
}
