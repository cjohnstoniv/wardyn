// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"testing"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/types"
)

// TestNewRunRowRecordsLaunchGoverned: a run row records its launch as governed unless its ceiling is the operator's.
func TestNewRunRowRecordsLaunchGoverned(t *testing.T) {
	for _, op := range []bool{false, true} {
		run := newRunRow(context.Background(), runRowInput{runID: uuid.New(), f: runFold{ceiling: governanceCeiling{Operator: op}}, req: createRunRequest{Agent: "claude-code"}})
		if run.LaunchGoverned == nil {
			t.Errorf("operator ceiling %v: LaunchGoverned is nil, want %v", op, !op)
		} else if *run.LaunchGoverned != !op {
			t.Errorf("operator ceiling %v: LaunchGoverned = %v, want %v", op, *run.LaunchGoverned, !op)
		}
	}
}

// TestStepRunRecordsLaunchGoverned: a run Wardyn launches itself (newStepRun: scan, record, harness login, probe,
// assistant) records its launch as governed unless the acting principal's ceiling is the operator's.
func TestStepRunRecordsLaunchGoverned(t *testing.T) {
	srv := New(baseTestConfig(newHarness(t), &dispatchTestStore{}))
	for _, op := range []bool{false, true} {
		run, _, err := srv.newStepRun(context.Background(), uuid.New(), "owner", "source scan", types.CC2, scanRunGovernance(governanceCeiling{Operator: op}), nil)
		if err != nil {
			t.Fatalf("operator ceiling %v: %v", op, err)
		}
		if run.LaunchGoverned == nil {
			t.Errorf("operator ceiling %v: LaunchGoverned is nil, want %v", op, !op)
		} else if *run.LaunchGoverned != !op {
			t.Errorf("operator ceiling %v: LaunchGoverned = %v, want %v", op, *run.LaunchGoverned, !op)
		}
	}
}
