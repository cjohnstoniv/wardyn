// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"strings"
	"time"

	"github.com/cjohnstoniv/wardyn/internal/types"
)

// flushMode is what a pause's flush does before the agent is held: a freeze only writes the sandbox's files to disk,
// a stop also asks the agent to exit so it saves its own state.
type flushMode int

const (
	flushSync flushMode = iota
	flushStop
)

// The outcomes a flush records on the run.pause row. A failed flush never blocks the pause.
const (
	flushOK          = "ok"
	flushTimeout     = "timeout"
	flushFailed      = "failed"
	flushUnsupported = "unsupported"
)

// flushSyncBound bounds a freeze's sync; the stop's wait (flushStopScript, 10 s) sits inside the exec's own bound
// (bringBackExecBound).
const flushSyncBound = 5 * time.Second

// flushStopBound is the stop flush's bound, inside the exec bound; a variable only so a test can shorten it.
var flushStopBound = bringBackExecBound

// What flushStopScript prints last: flushedMark once nothing but the sandbox's init is left and sync exited 0,
// exitedMark when the same is left but sync did not exit 0. The exit decides whether Resume must wait; the file flush
// is a separate result, so a missing or failing sync never reads as flushed.
const (
	flushedMark = "wardyn-flushed"
	exitedMark  = "wardyn-exited"
)

// flushSyncScript writes the sandbox's files to disk; it signals nothing.
var flushSyncScript = []string{"sync"}

// flushStopScript asks every process but PID 1 to exit (SIGTERM), so a harness writes its conversation, waits up to
// 10 s for them to go, then writes the files to disk. It kills nothing: the end's container stop takes whatever is left.
var flushStopScript = flushStopWait + flushStopTail

// flushStopWait is the stop script's signal and wait, up to the point sync runs.
var flushStopWait = `self=$$
kill -s TERM -1 2>/dev/null
n=0
while :; do
` + agentLeftWalk + `  [ -z "$left" ] && break
  n=$((n+1))
  [ "$n" -ge 20 ] && break
  sleep 0.5
done
`

// flushStopTail runs sync and reports what happened: left, the processes still there; else whether sync exited 0.
var flushStopTail = `sync; synced=$?
if [ -n "$left" ]; then echo "left:$left"; elif [ "$synced" -eq 0 ]; then echo ` + flushedMark + `; else echo ` + exitedMark + `; fi`

// flushAgent runs the pause's flush in run's sandbox and returns its outcome, and whether a stop flush saw every
// process but PID 1 exit (what Resume and settle rely on), which holds even when the sync after it failed. A sandbox
// Wardyn cannot exec into, or whose main process is not its idle one (agentStoppable), is unsupported and left as it is.
func (s *Server) flushAgent(ctx context.Context, run types.AgentRun, mode flushMode) (flush string, exited bool) {
	if s.cfg.Runner == nil || !s.agentStoppable(ctx, run) {
		return flushUnsupported, false
	}
	argv, bound := flushSyncScript, flushSyncBound
	if mode == flushStop {
		argv, bound = []string{"sh", "-c", flushStopScript}, flushStopBound
	}
	fctx, cancel := context.WithTimeout(ctx, bound)
	defer cancel()
	out, code, err := s.sandboxExecOutput(fctx, run.SandboxRef, argv...)
	switch {
	case fctx.Err() != nil:
		return flushTimeout, false
	case err != nil || code != 0:
		return flushFailed, false
	case mode == flushStop && strings.TrimSpace(out) == exitedMark:
		return flushFailed, true
	case mode == flushStop && strings.TrimSpace(out) != flushedMark:
		return flushFailed, false
	}
	return flushOK, mode == flushStop
}
