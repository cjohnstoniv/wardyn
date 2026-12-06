// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"encoding/json"
	"math"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/types"
	sdk "github.com/cjohnstoniv/wardyn/pkg/client"
)

// completionWait is how long --wait keeps reading a FAILED run's audit trail for its run.complete row from a server
// that does not send the run's own exit code (var for tests). The run's event stream can announce the terminal state
// before that row is written, and the row can land later than one poll.
var completionWait = 30 * time.Second

// exitOf is the agent's exit code for a run that has reached a terminal state, and whether one was recorded. The run's
// own exit_code is stored by the write that ends it, so it is read first. Without it, the run.complete row is read, and
// a FAILED run with no code yet is read again: a run that never started its agent (an image that cannot be pulled, a
// dispatch refused) has no code and no row to wait for. A server that sends exit_code says so with its version, and its
// FAILED run with none is read once more after a poll, in case the row lands just after the state. A server that does
// not send it is polled for up to completionWait, since for it the row is the only source.
func exitOf(waitCtx context.Context, c *sdk.Client, runID uuid.UUID, run types.AgentRun) (code int, known bool) {
	if run.ExitCode != nil {
		return *run.ExitCode, true
	}
	code, known = agentExitCode(waitCtx, c, runID)
	if run.State != types.RunFailed || (known && code != 0) {
		return code, known
	}
	if !known && !serverSendsExitCode(waitCtx, c) {
		return awaitCompletionRow(waitCtx, c, runID)
	}
	select {
	case <-waitCtx.Done():
	case <-time.After(waitPollInterval):
	}
	return agentExitCode(waitCtx, c, runID)
}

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

// exitCodeSince is the first release whose GET /runs/{id} carries exit_code.
const exitCodeSince = "0.11.0-rc.13"

// serverSendsExitCode reports whether the server's version is exitCodeSince or later. A version it cannot read (a failed
// /healthz, a development build) is "no": the run.complete poll is the safe way to wait, only slower.
func serverSendsExitCode(ctx context.Context, c *sdk.Client) bool {
	raw, err := c.Healthz(ctx)
	if err != nil {
		return false
	}
	var h struct {
		Version string `json:"version"`
	}
	if json.Unmarshal(raw, &h) != nil {
		return false
	}
	return releaseAtLeast(h.Version, exitCodeSince)
}

// releaseAtLeast reports whether version v, "major.minor.patch" with an optional "-rc.N" and "+build", is at least
// floor, written the same way. A version either side that is not in that form is not at least anything.
func releaseAtLeast(v, floor string) bool {
	core := func(s string) (parts []int, rc int, ok bool) {
		s, _, _ = strings.Cut(s, "+")
		s, pre, hasPre := strings.Cut(s, "-")
		if parts = releaseParts(s); parts == nil {
			return nil, 0, false
		}
		if !hasPre {
			return parts, math.MaxInt, true // a release sorts after its release candidates
		}
		n, err := strconv.Atoi(strings.TrimPrefix(pre, "rc."))
		return parts, n, err == nil && strings.HasPrefix(pre, "rc.")
	}
	vp, vrc, vok := core(v)
	mp, mrc, mok := core(floor)
	if !vok || !mok {
		return false
	}
	for i := range 3 {
		if vp[i] != mp[i] {
			return vp[i] > mp[i]
		}
	}
	return vrc >= mrc
}
