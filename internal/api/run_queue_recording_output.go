// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// queueRecordingOnly is whether a waiting run is held to targets that take recording-only (placementDemand), so the
// queue binds no runner its start would refuse. The launch's own answer, stored at enqueue from its effective policy
// (queuedLaunch.RecordingOnly), stands, raised by a binding ceiling that asks for it now. A launch queued by an older
// build has none, and is resolved from what it names: an inline policy, a stored policy, a launch preset's own request,
// or else the default policy it starts from (the ceiling's spec, as resolvePolicy gives it) with any policy overlay
// laid on. A read that failed is an error, and the run keeps its place.
func (s *Server) queueRecordingOnly(ctx context.Context, req createRunRequest, launch queuedLaunch, c governanceCeiling) (bool, error) {
	if recordingOnlyDemand(types.RunPolicySpec{}, c) {
		return true, nil
	}
	if launch.RecordingOnly != nil {
		return *launch.RecordingOnly, nil
	}
	out, err := s.requestRecordingOutput(ctx, req, c, true)
	return out.AtLeast("") == types.RecordingOutputOnly, err // an unknown value reads as recording-only
}

// requestRecordingOutput is the recording_output of the policy req starts from; preset follows a launch preset once.
func (s *Server) requestRecordingOutput(ctx context.Context, req createRunRequest, c governanceCeiling, preset bool) (types.RecordingOutput, error) {
	switch {
	case req.InlinePolicy != nil:
		return req.InlinePolicy.RecordingOutput, nil
	case req.PolicyID != nil:
		p, err := s.cfg.Store.GetPolicy(ctx, *req.PolicyID)
		if errors.Is(err, store.ErrNotFound) { // the start refuses the run for it
			return "", nil
		}
		if err != nil {
			return "", fmt.Errorf("read the run's stored policy: %w", err)
		}
		return p.Spec.RecordingOutput, nil
	case req.Preset != "" && preset:
		p, err := s.cfg.Store.GetLaunchPreset(ctx, req.Preset)
		if errors.Is(err, store.ErrNotFound) {
			return "", nil
		}
		if err != nil {
			return "", fmt.Errorf("read the run's launch preset: %w", err)
		}
		var inner createRunRequest
		if err := json.Unmarshal(p.Request, &inner); err != nil {
			return "", nil
		}
		return s.requestRecordingOutput(ctx, inner, c, false)
	}
	// The default policy, with the overlay's own value laid on it when the overlay names one.
	out := c.Spec.RecordingOutput
	var ov struct {
		RecordingOutput *types.RecordingOutput `json:"recording_output"`
	}
	if len(req.PolicyOverlay) > 0 && json.Unmarshal(req.PolicyOverlay, &ov) == nil && ov.RecordingOutput != nil {
		out = *ov.RecordingOutput
	}
	return out, nil
}
