// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

//go:build !race

package contentscan

// raceDetector is true in a -race build, where the vendored rules' regular expressions run far slower than in a
// normal one, so a wall-clock bound is set longer there.
const raceDetector = false
