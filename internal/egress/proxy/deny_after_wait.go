package proxy

import (
	"context"

	"github.com/cjohnstoniv/wardyn/internal/egress"
)

// deniedNow re-reads the destination's host verdict for a request that waited on a person: true when the run's
// policy now denies it, or the verdict cannot be read. It is admission's own call (gateConnect), so the host and
// port are judged exactly as they were before the wait; a live egress edit's denies are in it (evalHost reads the live list first).
func (p *Proxy) deniedNow(ctx context.Context, req egress.Request) bool {
	v, err := p.evaluator.EvaluateHost(ctx, req)
	return err != nil || v == egress.VerdictDeny
}
