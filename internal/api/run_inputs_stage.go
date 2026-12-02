// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"errors"
	"log/slog"
	"strconv"
	"time"

	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// runInputStageTimeout bounds the staging exec and its wait, so a hung sandbox cannot hold the dispatch forever.
var runInputStageTimeout = 2 * time.Minute

// runInputsDir is the memory-backed folder the server stages run's inputs into: a name it picks for the run, so a
// reused home or a caller's name never decides it.
func runInputsDir(run types.AgentRun) string { return "/dev/shm/wardyn-inputs-" + run.ID.String() }

// applyRunInputsEnv names the inputs folder for a run created with inputs. The value is a path, not metadata. It reads
// the count dispatch took once before anything was claimed (runInputsPlaceable), never the store again.
func (s *Server) applyRunInputsEnv(env map[string]string, run types.AgentRun) {
	if run.InputCount > 0 {
		env["WARDYN_INPUTS_DIR"] = runInputsDir(run)
	}
}

// runInputsPlaceable reads the run's durable input count once, before anything is claimed, and keeps it on run for the
// environment and the staging to use. It ends the run, and reports false, when the count cannot be read or when the
// run is placed where the server cannot stage: a registered runner, a Kubernetes substrate, or one it cannot name.
// It is the backstop of the create gate for a run that was queued or placed before the gate knew.
func (s *Server) runInputsPlaceable(ctx context.Context, run *types.AgentRun) bool {
	ris, ok := s.runInputStore()
	if !ok {
		return true
	}
	n, err := ris.RunInputCount(ctx, run.ID)
	if err != nil {
		slog.ErrorContext(ctx, "wardynd: the run's input count could not be read", slog.String("run_id", run.ID.String()), slog.Any("err", err))
		s.failRunInputStage(context.WithoutCancel(ctx), *run, "", types.RunPending, "count", -1, "the run's inputs could not be read")
		return false
	}
	run.InputCount = n
	if n == 0 || (run.RunnerID == nil && s.substrateStagesInputs(ctx, run.RunnerPoolExecutor, run.ConfinementClass)) {
		return true
	}
	s.failRunInputStage(context.WithoutCancel(ctx), *run, "", types.RunPending, "runner", -1, "run inputs need an exec-capable Docker sandbox on this server")
	return false
}

// failRunInputStage is the one way staging ends a run: an audit row naming the step, the sandbox stopped, the run FAILED.
func (s *Server) failRunInputStage(ctx context.Context, run types.AgentRun, ref string, from types.RunState, step string, code int, sentence string) bool {
	s.recordAudit(ctx, s.auditEvent(&run.ID, types.ActorSystem, "wardynd", "run.input.stage", run.ID.String(), "failure",
		mustJSON(map[string]any{"exit_code": code, "step": step})))
	s.stopSandboxOrAudit(ctx, run.ID, ref, "run.input.stage")
	s.failAndRevoke(ctx, run.ID, from, sentence)
	return false
}

// stageRunInputs gives a run created with inputs its files before its task starts, and reports false once it failed
// the run. It is the server's, not the launcher's: an older launcher, a custom image or a prewrapped one cannot skip
// it, and a count that outlives the rows fails closed rather than starting the task without them. It works from the
// count dispatch read once (runInputsPlaceable); a run with none takes no exec. The staging is its own exec session,
// unrecorded and with both streams discarded (runner.StageViaExecStream), so nothing the image prints reaches the
// task's output, replay or recording, and an exec-less or Kubernetes sandbox that cannot repeat an exec ends the run
// here, before its task.
func (s *Server) stageRunInputs(ctx context.Context, run types.AgentRun, ref string) bool {
	n := run.InputCount
	if n == 0 {
		return true
	}
	ris, ok := s.runInputStore()
	if !ok {
		return s.failRunInputStage(ctx, run, ref, types.RunRunning, "count", -1, "the run's inputs could not be read")
	}
	if run.RunnerID != nil || !s.substrateStagesInputs(ctx, run.RunnerPoolExecutor, run.ConfinementClass) || !s.refStagesInputs(ctx, ref) {
		return s.failRunInputStage(ctx, run, ref, types.RunRunning, "runner", -1, "run inputs need an exec-capable Docker sandbox on this server")
	}
	rows, err := ris.ListRunInputs(ctx, run.ID)
	if err != nil || len(rows) < n {
		return s.failRunInputStage(ctx, run, ref, types.RunRunning, "rows", -1, "the run's inputs are no longer kept (deleted, erased or expired); start a new run")
	}
	var total int64
	for _, in := range rows {
		total += in.Size
	}
	// The timeout bounds the exec and its wait only: failing the run after it runs on the caller's own context.
	execCtx, cancel := context.WithTimeout(ctx, runInputStageTimeout)
	defer cancel()
	argv := []string{"/bin/sh", "-c", stageInputsScript, "wardyn-stage-inputs", run.ID.String(), strconv.Itoa(n)}
	code, xerr := runner.StageViaExecStream(execCtx, s.cfg.Runner, ref, argv)
	if xerr != nil || code != 0 {
		if xerr != nil {
			code = -1
			var se *runner.StageError
			class := "exec_failed"
			if errors.As(xerr, &se) {
				class = se.Class
			}
			slog.ErrorContext(ctx, "wardynd: staging a run's inputs failed", slog.String("run_id", run.ID.String()), slog.String("class", class))
		}
		step, sentence := runInputStageFailure(code)
		return s.failRunInputStage(ctx, run, ref, types.RunRunning, step, code, sentence)
	}
	if err := ris.MarkRunInputsStaged(ctx, run.ID); err != nil {
		if err = ris.MarkRunInputsStaged(ctx, run.ID); err != nil {
			return s.failRunInputStage(ctx, run, ref, types.RunRunning, "mark", 0, "the run's inputs were staged but could not be recorded")
		}
	}
	s.recordAudit(ctx, s.auditEvent(&run.ID, types.ActorSystem, "wardynd", "run.input.stage", run.ID.String(), "success",
		mustJSON(map[string]any{"count": n, "bytes": total})))
	return true
}

// runInputStageFailure is the step and the sentence for the staging script's exit code.
func runInputStageFailure(code int) (step, sentence string) {
	switch code {
	case 10:
		return "tools", "the image has no curl or sha256sum, which run inputs need"
	case 11:
		return "tmpfs", "the sandbox has no memory-backed /dev/shm for run inputs"
	case 12:
		return "dir", "the run's input folder already existed"
	case 13:
		return "fetch", "a run input could not be fetched"
	case 14:
		return "manifest", "the run's input list did not match"
	case 15:
		return "verify", "a run input did not match its size or sha256"
	}
	return "exec", "run inputs could not be staged"
}

// stageInputsScript is POSIX sh with no bash feature, so it runs in any image with /bin/sh, curl and sha256sum. It
// writes each input into a new memory-backed folder, named by input id and checked against its size and sha256
// before it appears; on any failure it removes the whole folder. The caller's name is only ever the manifest's last
// column, never a path.
const stageInputsScript = `# wardyn-stage-inputs <run-id> <count>
set -eu
umask 077
run=$1 count=$2
command -v curl >/dev/null 2>&1 && command -v sha256sum >/dev/null 2>&1 || exit 10
grep -q '^[^ ]* /dev/shm tmpfs ' /proc/mounts || exit 11
dir=/dev/shm/wardyn-inputs-$run
mkdir -m 700 "$dir" || exit 12
trap 'rm -rf "$dir"' EXIT
set -C
proxy=${WARDYN_PROXY_URL:-http://wardyn-proxy:3128}
base=${proxy%/}/wardyn/v1/run-inputs/$run
curl -fsS --noproxy '*' "$base" > "$dir/.inputs.part" || exit 13
[ "$(wc -l < "$dir/.inputs.part")" -eq "$count" ] || exit 14
tab=$(printf '\t')
while IFS=$tab read -r id size sum name; do
    case $id in '' | *[!0-9a-f-]*) exit 14 ;; esac
    curl -fsS --noproxy '*' "$base/$id" > "$dir/.$id.part" || exit 13
    [ "$(wc -c < "$dir/.$id.part")" -eq "$size" ] || exit 15
    [ "$(sha256sum < "$dir/.$id.part" | cut -c1-64)" = "$sum" ] || exit 15
    chmod 400 "$dir/.$id.part"
    mv "$dir/.$id.part" "$dir/$id"
done < "$dir/.inputs.part"
chmod 400 "$dir/.inputs.part"
mv "$dir/.inputs.part" "$dir/inputs.tsv"
trap - EXIT
`
