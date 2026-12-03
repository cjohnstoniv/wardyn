// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package remote

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/runnerwire"
)

var _ runner.GateReleaser = (*Substrate)(nil)

// ReleaseGate asks the runner to release the held agent pod rel names. Only the runner's gate_not_released
// answer, which its substrate sent after certifying that nothing applied, is runner.ErrGateNotReleased
// (runnerwire.Error matches it). Every other error is returned as it is, which the caller reads as an unknown
// outcome: a generic refusal, an unknown or missing code, a lost link, the caller's deadline, and the
// call layer's own refusals.
func (s *Substrate) ReleaseGate(ctx context.Context, rel runner.GateRelease) error {
	if err := s.own(rel.Ref); err != nil {
		return err
	}
	return s.call(ctx, runnerwire.MethodReleaseGate, rel, nil)
}

// AwaitGatedStart waits on the runner for the released pod's containers and reports where they run.
// Only the runner's gate_gone answer is runner.ErrGateGone; every other error is returned as it is, except that the
// release's gate_not_released code, which this verb's runner never sends, is read as an internal failure so it can
// never pass for a release that did not apply.
func (s *Substrate) AwaitGatedStart(ctx context.Context, rel runner.GateRelease, onWaiting func(detail string)) (*runner.SandboxWhere, error) {
	if err := s.own(rel.Ref); err != nil {
		return nil, err
	}
	var res runnerwire.AwaitGatedStartResult
	err := s.call(ctx, runnerwire.MethodAwaitGatedStart, rel, &res, runnerwire.WithEvents(func(ev runnerwire.Event) {
		var w runnerwire.Waiting
		if ev.Kind == runnerwire.EventWaiting && onWaiting != nil && json.Unmarshal(ev.Data, &w) == nil {
			onWaiting(w.Detail)
		}
	}))
	var we *runnerwire.Error
	if errors.As(err, &we) && we.Code == runnerwire.CodeGateNotReleased {
		return nil, &runnerwire.Error{Code: runnerwire.CodeInternal, Message: err.Error()}
	}
	if err != nil {
		return nil, err
	}
	return res.Where, nil
}
