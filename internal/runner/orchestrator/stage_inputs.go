// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package orchestrator

import (
	"context"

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
