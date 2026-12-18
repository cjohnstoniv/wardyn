// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package proxy

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/egress"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// TestEvaluate_ApprovalDenialRowsCarryTheApprovalID: a first-use denial names
// the approval a person decided, whether the answer came from polling the
// pending row or from the cached denial that serves the next request. A
// standing policy denial has no approval to name.
func TestEvaluate_ApprovalDenialRowsCarryTheApprovalID(t *testing.T) {
	apID := uuid.New()
	cp, _ := decidedCP(t, apID, types.ApprovalDenied, types.ScopeRun, nil)
	ap := newApprovalClient(cp.URL, newTokenSource("tok"), uuid.New(), cp.Client())
	seed(ap, "denied.test", hostApproval{
		state: apPending, approvalID: apID, lastPoll: time.Now().Add(-2 * pendingPollFloor),
	})
	p, _ := newTestProxy(t, types.RunPolicySpec{FirstUseApproval: types.FirstUseDenyWithReview},
		"127.0.0.1:1", ap, nil)

	for _, step := range []string{"first denial (pending row polled)", "cached denial"} {
		decision, _, log := p.evaluate(context.Background(), "denied.test", 443, "CONNECT", "")
		if decision != egress.Deny || log == nil || log.RuleSource != "approval:denied" {
			t.Fatalf("%s: decision %q log %+v, want deny by approval:denied", step, decision, log)
		}
		if log.ApprovalID == nil || *log.ApprovalID != apID {
			t.Errorf("%s: approval id = %v, want %s", step, log.ApprovalID, apID)
		}
	}

	standing, _ := newTestProxy(t, types.RunPolicySpec{FirstUseApproval: types.FirstUseAlwaysDeny},
		"127.0.0.1:1", nil, nil)
	_, _, log := standing.evaluate(context.Background(), "other.test", 443, "CONNECT", "")
	if log == nil || log.ApprovalID != nil {
		t.Errorf("standing policy denial approval id = %+v, want none", log)
	}
}
