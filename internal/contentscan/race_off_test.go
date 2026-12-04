// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

//go:build !race

package contentscan

// raceDetector is true in a -race build, where the vendored rules' regular expressions run far slower than a
// wall-clock bound on the request path can hold.
const raceDetector = false
