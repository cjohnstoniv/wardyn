// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package runner

import "context"

type recordingOnlyKey struct{}

// WithRecordingOnly marks ctx as acting for a recording-only run (SandboxSpec.RecordingOnly) on a call that carries no
// spec, a revive's StartSandbox: a substrate that sends the call on to a runner judges that runner's own caps first
// and refuses one that would let the run's output reach a container log.
func WithRecordingOnly(ctx context.Context) context.Context {
	return context.WithValue(ctx, recordingOnlyKey{}, true)
}

// RecordingOnlyOf is whether ctx acts for a recording-only run (WithRecordingOnly).
func RecordingOnlyOf(ctx context.Context) bool {
	v, _ := ctx.Value(recordingOnlyKey{}).(bool)
	return v
}
