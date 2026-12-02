// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package sinks

// ExportsSpans reports whether f holds an otlp sink with traces on. Run tracing needs it (features.run_tracing).
func (f *Fanout) ExportsSpans() bool {
	return f.otlp(func(c OTLPConfig) bool { return c.Traces })
}

// RelaysSandboxSpans reports whether f holds an otlp sink with sandbox_traces on.
func (f *Fanout) RelaysSandboxSpans() bool {
	return f.otlp(func(c OTLPConfig) bool { return c.SandboxTraces })
}

// otlp reports whether any otlp child's config satisfies ok. Nil-safe.
func (f *Fanout) otlp(ok func(OTLPConfig) bool) bool {
	if f == nil {
		return false
	}
	for _, c := range f.children {
		if s, isOTLP := c.sink.(*OTLPSink); isOTLP && s != nil && ok(s.cfg) {
			return true
		}
	}
	return false
}
