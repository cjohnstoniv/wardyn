// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"

	"github.com/cjohnstoniv/wardyn/internal/types"
)

// evidenceWardyn is the evidence_source of a row the organisation's own proxy or engine witnessed.
const evidenceWardyn types.RunEvidenceSource = "wardyn"

// decisionOrigin says who can attest a decision post's call record and span ids. It reads only the authenticated
// request, never the body. The organisation's own in-process engine (viaOrgCall) is Wardyn's own witness, though its
// calls carry the relay key. A post through a runner's relay stream, or for a run placed on a runner or recorded as
// runner-asserted, is the runner's claim. A post whose run the request does not carry is classed the stricter way.
func decisionOrigin(ctx context.Context) types.RunEvidenceSource {
	if viaOrgCall(ctx) {
		return evidenceWardyn
	}
	if _, relayed := relayRunner(ctx); relayed {
		return types.RunEvidenceRunnerAsserted
	}
	run, ok := liveRunFromContext(ctx)
	if !ok || run.RunnerID != nil || run.EvidenceSource == types.RunEvidenceRunnerAsserted {
		return types.RunEvidenceRunnerAsserted
	}
	return evidenceWardyn
}
