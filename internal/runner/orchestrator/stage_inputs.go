// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package orchestrator

import (
	"context"
	"errors"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/runner"
)

// StageInputs stages a run's inputs into ref's sandbox on the substrate that owns ref. A registered runner's
// substrate forwards the generation-bound call (runner.InputStager); a Docker or Kubernetes driver on this server is
// staged through its own ExecStream (runner.StageViaExecStream), so the staging is never a second Exec on a
// Kubernetes sandbox, where the agent's is the only one.
func (o *Orchestrator) StageInputs(ctx context.Context, ref string, runID uuid.UUID, count int) (int, error) {
	s, err := o.subForRef(ctx, ref)
	if err != nil {
		return 0, err
	}
	if st, ok := s.(runner.InputStager); ok {
		return st.StageInputs(ctx, ref, runID, count)
	}
	return runner.StageViaExecStream(ctx, s, ref, runID, count)
}

var _ runner.InputStager = (*Orchestrator)(nil)

// ExecutionAttempted forwards runner.ExecutionProver to the registered runner that owns ref. A substrate of this
// deployment cannot say.
func (o *Orchestrator) ExecutionAttempted(ctx context.Context, ref string, generation uuid.UUID) (bool, error) {
	s, err := o.subForRef(ctx, ref)
	if err != nil {
		return true, err
	}
	p, ok := s.(runner.ExecutionProver)
	if !ok {
		return true, errors.New("orchestrator: this substrate does not record execution attempts")
	}
	return p.ExecutionAttempted(ctx, ref, generation)
}

var _ runner.ExecutionProver = (*Orchestrator)(nil)
