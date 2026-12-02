// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"

	"github.com/cjohnstoniv/wardyn/internal/types"
)

// Run tracing works end to end on this release, so the key is always available. Turning it on needs an otlp sink that
// exports spans: without one, runs would send parent ids that no collector ever receives.
func init() {
	registerSiteFeature(featureRunTracing, siteFeatureHook{
		available: func() bool { return true },
		validate: func(_ context.Context, s *Server, next, _ *types.SiteFeatureSwitches) error {
			if next == nil || next.RunTracing == nil || next.RunTracing.Enabled == nil || !*next.RunTracing.Enabled || s.cfg.TraceSpans {
				return nil
			}
			return &siteFeatureRefusal{reason: reasonRunTracingNeedsTraces,
				msg: `features.run_tracing needs the otlp audit sink with "traces": true (WARDYN_AUDIT_SINKS); set it and restart first`}
		},
	})
}
