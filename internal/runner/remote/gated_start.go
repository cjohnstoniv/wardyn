// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package remote

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/runnerwire"
)

var _ runner.GateReleaser = (*Substrate)(nil)

// refusedByRunner is whether err is the runner's own reply declining the call, before it did anything.
// A dropped link, the caller's deadline and an internal failure are not.
func refusedByRunner(err error) bool {
	var re *runnerwire.Error
	return errors.As(err, &re) && re.Code == runnerwire.CodeRefused
}

// ReleaseGate asks the runner to release the held agent pod rel names. Only the runner's own refusal
// is runner.ErrGateNotReleased: it answered before touching the pod. Every other error, a lost link
// and the caller's deadline among them, is returned as it is, which the caller reads as an unknown
// outcome.
func (s *Substrate) ReleaseGate(ctx context.Context, rel runner.GateRelease) error {
	if err := s.own(rel.Ref); err != nil {
		return err
	}
	err := s.call(ctx, runnerwire.MethodReleaseGate, rel, nil)
	if refusedByRunner(err) {
		return fmt.Errorf("%w: %w", runner.ErrGateNotReleased, err)
	}
	return err
}

// AwaitGatedStart waits on the runner for the released pod's containers and reports where they run.
// The runner's refusal is runner.ErrGateGone: it holds no released pod under rel.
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
	if refusedByRunner(err) {
		return nil, fmt.Errorf("%w: %w", runner.ErrGateGone, err)
	}
	if err != nil {
		return nil, err
	}
	return res.Where, nil
}
