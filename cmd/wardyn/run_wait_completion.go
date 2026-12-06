// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"time"

	"github.com/google/uuid"

	sdk "github.com/cjohnstoniv/wardyn/pkg/client"
)

// completionWait is how long --wait keeps reading a FAILED run's audit trail for its run.complete row (var for
// tests). The run's event stream can announce the terminal state before that row is written, and the row can land
// later than one poll.
var completionWait = 30 * time.Second

// awaitCompletionRow reads a FAILED run's agent exit code again every poll until its run.complete row appears, for
// up to completionWait. The sleep ends at the wait's deadline too; the read after it is then cut, and known stays
// false, which the caller turns into exit 1.
func awaitCompletionRow(waitCtx context.Context, c *sdk.Client, runID uuid.UUID) (code int, known bool) {
	giveUp := time.Now().Add(completionWait)
	for {
		select {
		case <-waitCtx.Done():
		case <-time.After(waitPollInterval):
		}
		code, known = agentExitCode(waitCtx, c, runID)
		if known || waitCtx.Err() != nil || !time.Now().Before(giveUp) {
			return code, known
		}
	}
}
