// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"github.com/cjohnstoniv/wardyn/internal/groundtruth"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// reduceGvisorRow holds a gVisor stream's row to the bounded, validated fields of an operator-level row, and says
// whether it did (the caller then skips its run checks and masking). It is asked twice for each event: before the run
// is looked up, and after, when a run that failed a check has been cleared from the row. A row of the stream keeps a
// run only as a coverage row of exactly the shape the receiver writes (groundtruth.GvisorCoverageKeepsRun); every
// other row, including one a downgrade left run-less, keeps no sender text, because the run's own secrets mask
// nothing on a row with no run and the Sentry's strings are not trusted. A row that named a run says why it lost it.
// The recording masker still masks the reduced row.
func reduceGvisorRow(ev *types.AuditEvent) bool {
	if !groundtruth.IsGvisorStream(ev) {
		return false
	}
	reason := ""
	if ev.RunID != nil {
		reason = "gvisor_unattributed"
	}
	return groundtruth.ReduceGvisorRow(ev, reason)
}
