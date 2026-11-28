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

// flushedMark is what flushStopScript prints once nothing but the sandbox's init is left.
const flushedMark = "wardyn-flushed"

// flushSyncScript writes the sandbox's files to disk; it signals nothing.
var flushSyncScript = []string{"sync"}

// flushStopScript asks every process but PID 1 to exit (SIGTERM), so a harness writes its conversation, waits up to
// 10 s for them to go, then writes the files to disk. It kills nothing: the end's container stop takes whatever is left.
var flushStopScript = `self=$$
kill -s TERM -1 2>/dev/null
n=0
while :; do
` + agentLeftWalk + `  [ -z "$left" ] && break
  n=$((n+1))
  [ "$n" -ge 20 ] && break
  sleep 0.5
done
sync
if [ -z "$left" ]; then echo ` + flushedMark + `; else echo "left:$left"; fi`

// flushAgent runs the pause's flush in run's sandbox and returns its outcome. A sandbox Wardyn cannot exec into, or
// whose main process is not its idle one (agentStoppable), is unsupported and left as it is.
func (s *Server) flushAgent(ctx context.Context, run types.AgentRun, mode flushMode) string {
	if s.cfg.Runner == nil || !s.agentStoppable(ctx, run) {
		return flushUnsupported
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
		return flushTimeout
	case err != nil || code != 0:
		return flushFailed
	case mode == flushStop && strings.TrimSpace(out) != flushedMark:
		return flushFailed
	}
	return flushOK
}
