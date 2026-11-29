// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package conformance

import (
	"testing"

	"github.com/cjohnstoniv/wardyn/internal/runner"
)

// afterCreate runs Options.AfterCreate for a create that succeeded; with none set it does nothing.
func (o Options) afterCreate(t *testing.T, spec runner.SandboxSpec, sb runner.Sandbox) {
	t.Helper()
	if o.AfterCreate != nil {
		o.AfterCreate(t, spec, sb)
	}
}
