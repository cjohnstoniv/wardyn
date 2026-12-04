// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"strings"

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

// groundtruthActionRefusal is the 400 an event's action draws, as a reason and a message, or "" when the sender may
// write it: an action outside kernel., then a gVisor stream action that is none of the six the stream writes.
func groundtruthActionRefusal(ev *types.AuditEvent) (reason, msg string) {
	if !strings.HasPrefix(ev.Action, groundtruth.KernelActionPrefix) {
		return reasonGroundtruthActionNotKernel, "action must use the kernel. prefix"
	}
	if groundtruth.UnknownGvisorAction(ev) {
		return reasonGroundtruthActionRefused, "action is not one of the gVisor stream's actions"
	}
	return "", ""
}
