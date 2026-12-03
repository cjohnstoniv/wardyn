// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package runner

import "context"

// A traced run (ProxyConfig.Trace) is held to the runner session its create is sent on. The remote substrate reads that
// session's caps: one that carries trace gets the proxy image it proved trace on (SandboxSpec.TraceProxyImage), and the
// runner starts the run's sidecar on exactly that image, whatever its own selection says by then; one that cannot carry
// trace hands the spec to the create's TraceDrop, if it has one, before anything is sent.

// TraceDrop takes the trace out of spec, a create about to be sent, and records why (why, the refusal the session's caps
// give); the create then goes on without it. An error ends the create.
type TraceDrop func(spec *SandboxSpec, why error) error

type traceDropKey struct{}

// WithTraceDrop is ctx carrying drop, the fallback of the traced create it is used for. A create with none (a revive, a
// move) is refused on a session that cannot carry its trace.
func WithTraceDrop(ctx context.Context, drop TraceDrop) context.Context {
	return context.WithValue(ctx, traceDropKey{}, drop)
}

// TraceDropFrom is the TraceDrop ctx carries, nil when it carries none.
func TraceDropFrom(ctx context.Context) TraceDrop {
	drop, _ := ctx.Value(traceDropKey{}).(TraceDrop)
	return drop
}
