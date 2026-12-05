// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"errors"
	"fmt"

	"github.com/cjohnstoniv/wardyn/internal/types"
)

// validateSiteRecording refuses a recording block whose level is not one (keystrokes are none).
func validateSiteRecording(r *types.SiteRecording) error {
	if r != nil && !r.Level.Valid() {
		return fmt.Errorf("recording.level: %q is not a recording level (off, terminal or screen_actions)", r.Level)
	}
	return nil
}

// validateRecordingLevel refuses a policy's recording value that is not a level.
func validateRecordingLevel(l types.RecordingLevel) error {
	if !l.Valid() {
		return fmt.Errorf("recording: %q is not a recording level (off, terminal or screen_actions)", l)
	}
	return nil
}

// validateRecordingOutput refuses a policy's recording_output that is not a value, and recording-only under a
// recording level of off: the recording would be the output's only home, and there would be none.
func validateRecordingOutput(level types.RecordingLevel, o types.RecordingOutput) error {
	switch {
	case !o.Valid():
		return fmt.Errorf("recording_output: %q is not a recording output (stream or recording-only)", o)
	case o == types.RecordingOutputOnly && level == types.RecordingOff:
		return errors.New("recording_output: recording-only keeps the output in the run's recording, so recording cannot be off")
	}
	return nil
}

// carryForwardSiteRecording keeps the stored recording block when the body does not name it, on the
// provider blocks' MDM re-apply terms, and stores an all-default block as none so a GET stays
// byte-identical to an install that never set one.
func carryForwardSiteRecording(cfg *types.SiteConfig, existing types.SiteConfig, present map[string]bool) {
	if !present["recording"] {
		cfg.Recording = existing.Recording
	} else if cfg.Recording != nil && *cfg.Recording == (types.SiteRecording{}) {
		cfg.Recording = nil
	}
}

// auditSiteRecording puts the organisation's effective recording level on the site_config.write row.
func auditSiteRecording(datum map[string]any, r *types.SiteRecording, named bool) {
	if r == nil && !named {
		return
	}
	datum["recording_level"] = string(r.OrgLevel())
	datum["recording_locked"] = r != nil && r.Locked
}
