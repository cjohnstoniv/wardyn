// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"github.com/cjohnstoniv/wardyn/internal/groundtruth"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// reduceGvisorRow holds a gVisor stream's row to the bounded, validated fields of an operator-level row, and says
// whether ev was one (the caller then skips its run checks and masking). Whatever the sender says, a point row is
// never a row of a run, and a run-less row of the stream keeps no sender text: the run's own secrets mask nothing
// on a row with no run, and the Sentry's strings are not trusted (groundtruth.ReduceGvisorRow). A row that named a
// run says why it lost it. The recording masker still masks the reduced row.
func reduceGvisorRow(ev *types.AuditEvent) bool {
	if !groundtruth.IsGvisorOperatorRow(ev) {
		return false
	}
	reason := ""
	if ev.RunID != nil {
		reason = "gvisor_unattributed"
	}
	groundtruth.ReduceGvisorRow(ev, reason)
	return true
}
