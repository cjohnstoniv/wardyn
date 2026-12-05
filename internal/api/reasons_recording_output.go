// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

// The reason of recording_output: recording-only: its dispatch refusal (run_recording_output.go).
const reasonRecordingOnlyRefused = "recording_only_refused" // the run would not be recorded, is a VM, or its target does not keep output out of its logs; it was not started
