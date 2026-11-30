// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package proxy

import (
	"context"

	"github.com/cjohnstoniv/wardyn/internal/egress"
)

// A request that waited on a person is judged against the run's host policy again before it is sent. The
// answer is admission's own call (gateConnect), so the host and port are judged exactly as they were before the
// wait, and a live egress edit's denies are in it (evalHost reads the live list first).
const (
	waitDeniedCause     = "the run's policy denied the host while the request waited"
	waitUnreadableCause = "the run's policy could not be read again after the request waited"
	waitUnknownCause    = "the run's policy gave a verdict for the host that this proxy does not know after the request waited"
)

// waitDenial says why a request that waited may not go on: cause for the decision row, detail for the sandbox.
type waitDenial struct{ cause, detail string }

// denialAfterWait re-reads the destination's host verdict for a request that waited on a person. It is nil only
// when the verdict is allow, or unknown (a first-use domain, still the approval candidate that was released). A deny,
// an evaluator error and a verdict this proxy does not recognise (an empty one included) all refuse, as admission
// does for the last two (evaluate's default arm).
func (p *Proxy) denialAfterWait(ctx context.Context, req egress.Request) *waitDenial {
	v, err := p.evaluator.EvaluateHost(ctx, req)
	switch {
	case err != nil:
		return &waitDenial{waitUnreadableCause, hostCallHeldPrefix + "the run's policy could not be read again."}
	case v == egress.VerdictAllow || v == egress.VerdictUnknown:
		return nil
	case v == egress.VerdictDeny:
		return &waitDenial{waitDeniedCause, hostCallHeldPrefix + "the run's policy now denies this host."}
	}
	return &waitDenial{waitUnknownCause, hostCallHeldPrefix + "the run's policy gave a verdict for this host that is not recognised."}
}

// deniedNow reports whether a request that waited on a person may no longer go on to its destination.
func (p *Proxy) deniedNow(ctx context.Context, req egress.Request) bool {
	return p.denialAfterWait(ctx, req) != nil
}
