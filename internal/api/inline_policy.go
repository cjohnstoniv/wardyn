// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"net/http"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/types"
)

// boundUserSpec is THE member bounding pipeline: three stages, in this order,
// turning a spec a member chose into one an admin authorized.
//  1. composer.Clamp against the member's ceiling: bounds egress, confinement,
//     TTL and grant KINDS, but NOT a stored-secret grant's SCOPE (which secret
//     pairs with which host), a secret-exfil primitive on its own. Hence 2.
//  2. filterUserGrants drops api_key/git_pat/ssh_key grants whose pairing the
//     operator did not eligible-list.
//  3. narrowUserInlinePolicy bounds the survivors to what THIS member holds.
//
// Every drop is AUDITED, not just warned (dryRun skips the write). One function
// so inline and stored branches bound identically. It takes the WHOLE ceiling
// (stage 1 needs MaxEphemeralDiskMiB). ok==false: already responded.
func (s *Server) boundUserSpec(ctx context.Context, w http.ResponseWriter, r *http.Request, spec types.RunPolicySpec, ceiling governanceCeiling, errPrefix string, dryRun bool) (types.RunPolicySpec, []string, bool) {
	spec, warnings, refusal := s.boundRunUserSpec(ctx, r, spec, ceiling, errPrefix, dryRun)
	return spec, warnings, !refusal.write(s, w, r)
}

// resolveRunPolicy resolves the RunPolicySpec + policy id for a run, writing its
// own HTTP error (ok=false). Fail closed; shared with handlePreflightRun:
//   - inline_policy and policy_id together => 400. inline_policy => for a MEMBER,
//     composer.Clamp to THEIR CEILING FIRST (an admin is unclamped), THEN
//     validatePolicySpec + validateInlineSecretRefs; NIL policy id; the
//     policy.inline.apply audit shows the clamped spec.
//   - else resolvePolicy (stored row, else the caller's CEILING), THEN
//     validateInlineSecretRefs (422, see CHANGELOG); a member's stored row gets
//     the three-stage pipeline when a governance profile applies.
//
// The ceiling is this PRINCIPAL's (effectiveCeiling). dryRun skips the audit; the
// 4th return is the member clamp warnings, shown by Review and the create 201.
func (s *Server) resolveRunPolicy(ctx context.Context, w http.ResponseWriter, r *http.Request, req *createRunRequest, dryRun bool) (types.RunPolicySpec, *uuid.UUID, []string, policySourceRecord, bool) {
	spec, id, warnings, source, refusal := s.resolveRunPolicyFacts(ctx, r, req, dryRun, true)
	return spec, id, warnings, source, !refusal.write(s, w, r)
}
