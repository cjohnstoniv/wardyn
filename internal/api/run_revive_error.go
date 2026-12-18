// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"net/http"

	"github.com/cjohnstoniv/wardyn/internal/runner"
)

// reviveError is a revive refusal: status is the HTTP answer, reason the
// machine-readable wire reason (#656 slice 3 — the same one recordAudit
// already wrote for every refusal below), lost says the revive failed after its claim with the run's
// proxy gone or going (so an egress edit awaits its containment), and fate is what reloseRun persisted.
type reviveError struct {
	status int
	msg    string
	reason string // errorBody.Reason, and adminRestartResult.Reason in a bulk restart
	lost   bool
	fate   reloseFate // a bulk restart's lost_again is fate == relostLost, as the audit row's is
}

func (e *reviveError) Error() string { return e.msg }

func reviveRefused(status int, reason, msg string) *reviveError {
	return &reviveError{status: status, reason: reason, msg: msg}
}

// reviveUnsupported is the refusal for a run whose substrate cannot replace
// its proxy (runner.ErrReviveUnsupported): a 409 with reasonReviveUnsupported,
// the same on the single-run revive and in each bulk-restart result.
func reviveUnsupported() *reviveError {
	return &reviveError{status: http.StatusConflict, msg: runner.ErrReviveUnsupported.Error(), reason: reasonReviveUnsupported}
}
