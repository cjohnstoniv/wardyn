// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package remote

import (
	"context"

	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/runnerwire"
)

// RecordingOnlyRefused is a recording-only spec's refusal by a session whose caps cannot keep its output out of every
// container log (recordsOnly).
const RecordingOnlyRefused = "This runner can't keep a run's output in its recording only: it doesn't record, or is older than this setting. Update the runner or turn its recording on."

// recordsOnly is whether a runner reporting c takes a recording-only run: it records, per run, and can make no copy of
// the output to the container log. Advertised reports it as TargetFacts.RecordingOnly, which placement and dispatch
// read; a create and an import read it again on the caps of the session they are sent on (refuseRecordingOnly), so a
// session replaced by an older runner's after dispatch read the facts never gets a spec it would decode as streaming.
func recordsOnly(c runnerwire.Caps) bool {
	return c.Support.SessionRecording && c.Support.RecordPerRun && c.Support.RecordingOnly
}

// refuseRecordingOnly refuses a recording-only spec on a session whose caps c are not recordsOnly.
func refuseRecordingOnly(c runnerwire.Caps, spec runner.SandboxSpec) error {
	if spec.RecordingOnly && !recordsOnly(c) {
		return runnerwire.Refuse(RecordingOnlyRefused)
	}
	return nil
}

// startJudged is StartSandbox for a recording-only run (runner.RecordingOnlyOf): judged on the caps of the session it
// is sent on, as a create is (pinCaps), so a runner downgraded since the run started, which would run the revived
// agent with its output copied to the container log, is refused and sent nothing.
func (s *Substrate) startJudged(ctx context.Context, args runnerwire.RefArgs) error {
	sess, c, err := s.pinCaps(ctx)
	if err != nil {
		return err
	}
	if err := refuseRecordingOnly(c, runner.SandboxSpec{RecordingOnly: true}); err != nil {
		return err
	}
	if judgedSendHook != nil {
		judgedSendHook()
	}
	return sess.Call(ctx, runnerwire.MethodStart, args, nil)
}
