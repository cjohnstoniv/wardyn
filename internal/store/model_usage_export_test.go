// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package store

// SetModelUsageBetweenReads installs f between RunModelUsage's reasons read and its templates read, and between
// UnitModelUsage's groups read and its reasons read, for the length of one test.
func SetModelUsageBetweenReads(f func()) (restore func()) {
	prev := modelUsageBetweenReads
	modelUsageBetweenReads = f
	return func() { modelUsageBetweenReads = prev }
}
