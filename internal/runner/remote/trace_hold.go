// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package remote

import (
	"context"

	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/runnerwire"
)

// holdTrace holds a traced create to c, the caps of the session it is pinned to, then runs CheckProxySettings on what
// is left. A session that carries trace (Caps.Carries) gets the proxy image it proved trace on, so the runner starts the
// sidecar on exactly that image; one that cannot hands the spec to the create's runner.TraceDrop, which takes the trace
// out and records why before anything is sent. A create with no TraceDrop keeps its trace and is refused. Whatever the
// caller put in TraceProxyImage is replaced: only the session's own caps name it.
func holdTrace(ctx context.Context, c runnerwire.Caps, spec *runner.SandboxSpec) error {
	spec.TraceProxyImage = ""
	switch drop := runner.TraceDropFrom(ctx); {
	case spec.ProxyConfig.Trace == nil:
	case c.Carries(runnerwire.ProxySettingTrace):
		spec.TraceProxyImage = c.TraceProxyImage
	case drop != nil:
		if err := drop(spec, NewProxySettingError(c, runnerwire.ProxySettingTrace)); err != nil {
			return err
		}
	}
	return CheckProxySettings(c, spec.ProxyConfig)
}
