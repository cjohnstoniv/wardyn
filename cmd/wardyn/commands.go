// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"text/tabwriter"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/spf13/cobra"

	"github.com/cjohnstoniv/wardyn/internal/types"
	// Aliased: every command constructor here takes a `client clientFn`
	// parameter that would otherwise shadow the package name.
	sdk "github.com/cjohnstoniv/wardyn/pkg/client"
)

// clientFn lazily builds the SDK client after persistent flags are parsed.
type clientFn func() *sdk.Client

// subcommandGroup gives a parent command that only GROUPS subcommands the
// exit-code contract the rest of the CLI holds: an unrecognised word under it is
// an error on stderr and a non-zero exit, exactly as an unrecognised top-level
// verb already is. A bare `wardyn <group>` is unchanged — it still prints help
// on stdout and exits 0.
//
// It sets BOTH fields, and both are load-bearing. `Args: cobra.NoArgs` alone
// does nothing here: cobra's Command.execute() returns flag.ErrHelp from its
// `if !c.Runnable()` check BEFORE it reaches ValidateArgs, and ExecuteC turns
// ErrHelp into "print help, return nil". A grouping parent with no RunE is not
// Runnable, so its Args validator is unreachable. The RunE makes it Runnable
// (and prints the same help for the bare invocation); NoArgs is then what
// refuses the typo. cobra's own root-level refusal comes from a different path
// (legacyArgs, which errors only for a command with no parent), which is why
// `wardyn bogus` always failed correctly while `wardyn setup bogus` did not.
//
// Applied at every grouping constructor rather than at the AddCommand site so
// the contract is visible in the file that defines the group.
//
// Does not apply to the root command: it already refuses an unknown verb, and
// does so through legacyArgs — which cobra's Find() consults only while Args is
// nil. Setting Args on the root would disable that path and leave the root
// non-Runnable, i.e. back to help-and-exit-0. Root's refusal is pinned by the
// same walk in TestUnknownSubcommandUnderEveryGroupIsAnError.
func subcommandGroup(cmd *cobra.Command) *cobra.Command {
	cmd.Args = cobra.NoArgs
	cmd.RunE = func(c *cobra.Command, _ []string) error { return c.Help() }
	return cmd
}

// parseID parses an id-like positional arg into a UUID, failing fast with a
// clear client-side message rather than posting a malformed path the server can
// only answer with an opaque 400/404. `what` names the noun (run/policy/approval).
func parseID(what, s string) (uuid.UUID, error) {
	id, err := uuid.Parse(s)
	if err != nil {
		return uuid.Nil, fmt.Errorf("invalid %s id %q: %w", what, s, err)
	}
	return id, nil
}

// setOptionalID parses an optional UUID-valued flag into a wire *uuid.UUID
// field. The server-side fields are pointers, so a malformed value could only
// ever come back as an opaque "invalid JSON body" 400 — parse client-side to
// fail fast with the flag's own name in the error. Empty (flag unset) is a
// no-op.
func setOptionalID(flag, s string, dst **uuid.UUID) error {
	if s == "" {
		return nil
	}
	id, err := uuid.Parse(s)
	if err != nil {
		return fmt.Errorf("parse %s %q: %w", flag, s, err)
	}
	*dst = &id
	return nil
}

// normalizeConfinement maps a friendly tier alias (fence/wall/vault, case-
// insensitive — see types.ConfinementClassNames) onto its CC wire code, so
// CLI/CI callers can script the names the UI shows instead of memorizing CC
// codes. Anything else (including "", "CC1"...) passes through unchanged,
// leaving the server as the single validator of unknown values.
func normalizeConfinement(s string) string {
	for cc, name := range types.ConfinementClassNames {
		if strings.EqualFold(s, name) {
			return string(cc)
		}
	}
	return s
}

// interactiveLine says what the new interactive sandbox does at start: it is idle
// only when no startup was asked for or the startup is none.
func interactiveLine(startup *sdk.RunStartup, id string) string {
	attach := "attach with `wardyn attach " + id + "`"
	switch {
	case startup == nil || startup.Kind == sdk.StartupNone:
		return "  interactive: sandbox is idle; " + attach
	case startup.Kind == sdk.StartupHarness:
		return "  interactive: starts " + startup.Tool + "; " + attach
	}
	return "  interactive: starts " + startup.Command + "; " + attach
}

// printRunNotes writes what a created run carries besides its id: a replay line when an earlier attempt with the
// same idempotency key created it, and the server's advisory warnings (workspace collision, dropped ssh grant).
// The run is live either way, so silence here is a degraded run no CI artifact records.
func printRunNotes(w io.Writer, run sdk.CreateRunResult) {
	if run.Replayed {
		fmt.Fprintf(w, "run %s was already created by an earlier attempt with this key\n", run.ID)
	}
	for _, warning := range run.Warnings {
		fmt.Fprintf(w, "  warning: %s\n", warning)
	}
}

// runCmd is the single "run" noun: a bare invocation creates a run, and the
// subcommands inspect, stop and export runs. "runs" stays as an alias so
// `wardyn runs list` keeps working.
func runCmd(client clientFn) *cobra.Command {
	var repo, agent, task, policyID, confinement, policyFile, image, taskMode, workspaceID string
	var title, description, file, correlationID, idempotencyKey string
	var devcontainerRepo, devcontainerRef, modelProvider, localFolder, localFolderRemote, runIn string
	var interactive, wait, createJSON, dryRun bool
	var timeout, maxWait time.Duration
	var mode runModeFlags
	var where runPlacementFlags
	var ends runEndFlags
	var sched runScheduleFlags
	var machine runMachineFlags
	var wallPreset runWallPreset
	cmd := &cobra.Command{
		Use:     "run",
		Aliases: []string{"runs"},
		Short:   "Create a governed agent run (subcommands list/get/grants/recording/kill/attach/ssh inspect, stop and connect to runs)",
		Args:    cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			// --repo is optional: a run with no repo comes up in an ephemeral
			// scratch dir. --agent is required EXCEPT for --task-mode exec with an
			// --image (or a workspace), where there is no agent harness to name;
			// the server is the authority and returns a 400 naming what is missing.
			if wait && interactive {
				return fmt.Errorf("--wait and --interactive are mutually exclusive (an interactive run never finishes on its own)")
			}
			if dryRun && wait {
				return fmt.Errorf("--dry-run and --wait are mutually exclusive (a dry run launches nothing to wait for)")
			}
			if wait && timeout <= 0 {
				return errNonPositiveTimeout(timeout) // before the run is created, not after
			}
			body := sdk.CreateRunRequest{
				Agent: agent, Repo: repo, Task: task,
				Title: title, Description: description,
				// normalizeConfinement resolves a fence/wall/vault alias to its CC
				// code; anything else (including already-CC1/2/3 or "") is unchanged.
				ConfinementClass: normalizeConfinement(confinement), Interactive: interactive,
				Image: image, TaskMode: taskMode,
				DevcontainerRepo: devcontainerRepo, DevcontainerRef: devcontainerRef,
				ModelProvider: modelProvider, RunIn: runIn,
			}
			// --policy is a policy UUID; --workspace attaches an onboarded
			// workspace by id (see setOptionalID for the parse-here rationale).
			if err := setOptionalID("--policy", policyID, &body.PolicyID); err != nil {
				return err
			}
			if err := setOptionalID("--workspace", workspaceID, &body.WorkspaceID); err != nil {
				return err
			}
			// The run-mode flags replace the older ones above and are never inferred.
			if err := applyRunModeFlags(&body, mode); err != nil {
				return err
			}
			if err := where.apply(&body); err != nil {
				return err
			}
			if err := ends.apply(&body); err != nil {
				return err
			}
			// The document replaces everything the flags built; the checks above ran
			// on flags it refuses to stand beside, so it is read after them.
			if file != "" {
				var err error
				if body, err = runFileRequest(cmd, client(), file, title, description); err != nil {
					return err
				}
				// The document may carry the legacy interactive flag; it gets the same --wait refusal and attach hint.
				interactive = body.Interactive
				if wait && interactive {
					return fmt.Errorf("--wait and the document's interactive: true are mutually exclusive (an interactive run never finishes on its own)")
				}
			}
			machine.apply(&body)
			body.CorrelationID = correlationID // after the document: it cannot carry one, as with the machine flags
			body.WallPreset = wallPreset.id
			if err := setLocalFolder(&body, localFolder, localFolderRemote, createJSON); err != nil {
				return err
			}
			if err := applyQueueWait(&body, cmd.Flags().Changed("max-wait"), maxWait, wait, timeout); err != nil {
				return err
			}
			if err := sched.apply(&body, wait); err != nil {
				return err
			}
			if err := applyInputs(cmd, client, &body, dryRun); err != nil {
				return err
			}
			if wait && body.Experience == sdk.ExperienceInteractive {
				return fmt.Errorf("--wait and --experience interactive are mutually exclusive (an interactive run never finishes on its own)")
			}
			// --policy-file supplies a JSON RunPolicySpec applied inline. It is
			// mutually exclusive with --policy; the server enforces that XOR — we
			// only surface a clear parse error client-side.
			if policyFile != "" {
				spec, err := readRunPolicyFile(policyFile)
				if err != nil {
					return err
				}
				body.InlinePolicy = &spec
			}
			// --dry-run posts the SAME body to the preflight endpoint instead of
			// launching: it resolves the policy through the launch chokepoint (so
			// an XOR violation / unknown secret / non-onboarded workspace fails
			// here exactly as it would at create) and mints nothing.
			if dryRun {
				return printPreflight(cmd.Context(), cmd.OutOrStdout(), client(), body, createJSON)
			}
			run, err := client().CreateRunWith(cmd.Context(), body, sdk.CreateRunOptions{IdempotencyKey: idempotencyKey})
			if err != nil {
				return err
			}
			if createJSON {
				// waitForRun prints and warnings go to stderr, so stdout stays
				// exactly one JSON object (the created run) for scripts to parse.
				if err := emitJSON(cmd.OutOrStdout(), run.AgentRun); err != nil {
					return err
				}
			} else {
				fmt.Fprintf(cmd.OutOrStdout(), "created run %s (state %s, confinement %s)\n", run.ID, run.State, run.ConfinementClass)
				printMachineCreatedLine(cmd, client(), body.Machine)
				fmt.Fprintf(cmd.OutOrStdout(), "  spiffe id: %s\n", run.SPIFFEID)
				fmt.Fprintln(cmd.OutOrStdout(), endLine(run.AgentRun))
				wallPreset.printLine(cmd.Context(), client(), cmd.OutOrStdout(), run.ID)
				// The image is resolved after the 201 (the build runs server-side),
				// so it is read back later with `wardyn run get`, never printed here.
				if interactive || body.Experience == sdk.ExperienceInteractive {
					fmt.Fprintln(cmd.OutOrStdout(), interactiveLine(body.Startup, run.ID.String()))
				}
			}
			printRunNotes(cmd.ErrOrStderr(), run)
			return seedThenWait(cmd, client(), run.ID, localFolder, localFolderRemote, wait, timeout)
		},
	}
	cmd.Flags().StringVar(&file, "file", "", "launch a kind: Run document (JSON or YAML, or '-' for stdin) instead of the flags below; "+
		"only --title, --description, --wall-preset, --wait, --timeout, --max-wait, --start-at, --time-zone, --machine-kind, --macos-base, --correlation-id, --idempotency-key, --json and --dry-run go with it. "+
		"A document's inline_policy is sent as an overlay on your default policy, not as a replacement")
	cmd.Flags().StringVar(&repo, "repo", "", "repository (org/name; optional — omit for an ephemeral scratch run)")
	cmd.Flags().StringVar(&agent, "agent", "", "agent name (e.g. claude-code)")
	cmd.Flags().StringVar(&task, "task", "", "human task description")
	cmd.Flags().StringVar(&title, "title", "", "short name for this run; runs sharing a title are grouped in the console (optional here, required in the console)")
	cmd.Flags().StringVar(&description, "description", "", "optional free-text note: why this run exists")
	cmd.Flags().StringVar(&correlationID, "correlation-id", "", "your own reference for this run, up to 128 characters of letters, digits and . _ : / - (optional; carried on the run's audit rows sent to audit sinks); keep it when you retry the same work: within it each approved MCP call is sent at most once per occurrence in 24 hours")
	cmd.Flags().StringVar(&idempotencyKey, "idempotency-key", "", "make a re-run of this command safe: with the same key, a second launch gets the first run back instead of starting another "+
		"(1 to 255 visible ASCII characters, kept 24 hours; default a fresh value per call, which protects nothing across processes). "+
		"In CI use a value stable across a job re-run, such as the build id and job name")
	cmd.Flags().StringVar(&policyID, "policy", "", "policy id (optional; uses the default policy if unset)")
	where.register(cmd)
	machine.register(cmd) // its flag checks send no request, so they run before the wall preset's lookup
	wallPreset.register(cmd, client)
	ends.register(cmd)
	cmd.Flags().StringVar(&workspaceID, "workspace", "", "onboarded workspace id to launch against (optional; seeds its source, egress, image and bound model creds — composes with --policy/--policy-file)")
	cmd.Flags().StringVar(&policyFile, "policy-file", "", "path to a JSON or YAML RunPolicySpec applied inline (optional; mutually exclusive with --policy, enforced server-side)")
	cmd.Flags().StringVar(&confinement, "confinement", "", "confinement class (CC1|CC2|CC3, or fence|wall|vault; optional — unset defaults to the strongest class the runner advertises at or above the policy minimum, never the bare minimum itself)")
	cmd.Flags().BoolVar(&interactive, "interactive", false, "interactive run: come up idle for 'wardyn attach'; --task, if set, seeds the session's startup shell command at boot instead (empty --task stays idle, today's default); use a never-reap policy (auto_stop_after_sec <= 0)")
	cmd.Flags().StringVar(&image, "image", "", "user-supplied base image (Bring Your Own Image; requires the server's image builder, mutually exclusive with devcontainer builds — enforced server-side; wraps the image only — nothing runs until inside the run's confinement tier, unlike --devcontainer-repo, which builds unconfined on the host)")
	cmd.Flags().StringVar(&devcontainerRepo, "devcontainer-repo", "", "git repo whose .devcontainer is built into the sandbox image (requires the server's image builder — WITHOUT it the run uses the convention image and the CLI prints a warning; mutually exclusive with --image; builds/runs on the host, unconfined — trust the repo)")
	cmd.Flags().StringVar(&devcontainerRef, "devcontainer-ref", "", "not supported yet: the image builder always builds --devcontainer-repo's default branch, and a run naming a ref is refused")
	cmd.Flags().StringVar(&modelProvider, "model-provider", "", "model provider id to run on (optional; unset uses the workspace's pinned provider, else the agent's default, else the one provider serving the agent — see GET /model-providers)")
	cmd.Flags().StringVar(&taskMode, "task-mode", "", "how the sandbox executes --task: harness (default; runs the agent) or exec (runs the task as a plain shell command — no agent, and the operator's model access is not auto-injected; an explicit policy grant or a workspace's declared secret still applies)")
	mode.bind(cmd.Flags())
	cmd.Flags().StringVar(&localFolder, "local-folder", "", "a folder on this computer to seed into the sandbox with 'wardyn sync': the agent starts only once this first sync completes (a task run whose SSH access is open; needs 'wardyn ssh-key ensure')")
	cmd.Flags().StringVar(&localFolderRemote, "local-folder-remote-dir", "", "where --local-folder lands in the sandbox, under /home/agent/ (default /home/agent/work)")
	client = breakGlassReasonFlag(cmd, client)
	runInFlag(cmd, &runIn)
	cmd.Flags().BoolVar(&dryRun, "dry-run", false, "resolve and check the run without launching it: prints the setup checklist and the confinement class that would be enforced")
	cmd.Flags().BoolVar(&wait, "wait", false, "block until the run reaches a terminal state and exit with the run's outcome (COMPLETED=0, FAILED=agent exit code, KILLED/STOPPED=2, timeout=124)")
	cmd.Flags().DurationVar(&maxWait, "max-wait", 0, "how long the run may wait for a free slot in a pool at its run limit (at least 1s; over 7 days is cut to 7). "+
		"With --wait and no --max-wait the request carries --timeout minus 60s for a --timeout of 2m or more, and half of --timeout for a shorter one, so a run that waits too long should end queue_timeout (exit 1) before --timeout (exit 124); that is the limit asked of the server, not a guarantee")
	cmd.Flags().DurationVar(&timeout, "timeout", 30*time.Minute, "give up waiting after this long (with --wait; exit 124). Bounds the requests too. Ending the wait does not end the run: a created run stays queued or keeps running (check it with 'wardyn run get', end it with 'wardyn run kill'). Must be positive")
	sched.register(cmd)
	addInputFlag(cmd)
	cmd.Flags().BoolVar(&createJSON, "json", false, "emit the created run (or the --dry-run checklist) as JSON (progress goes to stderr)")

	cmd.AddCommand(runListCmd(client), runGetCmd(client), runKillCmd(client), runPauseCmd(client), runResumeCmd(client),
		runGrantsCmd(client), runRecordingCmd(client), runWaitReadyCmd(client), runPolicyCmd(client),
		runLogsCmd(client), runOutputCmd(client), runSignInCmd(client), sshCmd(client), runExecCmd(client), runForwardCmd(client), runEditorCmd(client), runSupportCmd(client), sshProxyCmd(client), forwardReadyCmd())
	return cmd
}

// printPreflight renders the --dry-run checklist: one row per setup item plus
// the confinement class the run would actually enforce.
func printPreflight(ctx context.Context, w io.Writer, c *sdk.Client, body sdk.CreateRunRequest, asJSON bool) error {
	pf, err := c.Preflight(ctx, body)
	if err != nil {
		return err
	}
	if asJSON {
		return emitJSON(w, pf)
	}
	fmt.Fprintf(w, "dry run: not launched (enforced confinement %s)\n", pf.EnforcedConfinementClass)
	for _, warn := range pf.Warnings {
		fmt.Fprintf(w, "warning: %s\n", warn)
	}
	tw := newTab(w)
	fmt.Fprintln(tw, "STATUS\tLABEL\tKIND\tREQUIRED_BY\tDETAIL")
	for _, it := range pf.SetupItems {
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\n", it.Status, orDash(it.Label), it.Kind, orDash(it.RequiredBy), orDash(it.Detail))
	}
	return tw.Flush()
}

// waitPollInterval is how often --wait polls the run state (var for tests).
var waitPollInterval = 2 * time.Second

// completionWait is how long --wait keeps reading a FAILED run's audit trail for its run.complete row (var for
// tests). The run's event stream can announce the terminal state before that row is written, and the row can land
// later than one poll.
var completionWait = 30 * time.Second

// waitForRun polls the run until it is terminal and maps the outcome to the
// CLI's exit code: COMPLETED→0, FAILED→the agent's real exit code from the
// run.complete audit event (fallback 1), KILLED/STOPPED/ARCHIVED→2, timeout→124.
//
// timeout bounds the whole wait, requests included: every read below runs on a
// context that dies at the deadline, so a slow read is cut there (124) instead
// of being waited for and reported late. A terminal state read inside the
// budget still reports its real outcome; if the follow-up reads are cut off, a
// FAILED run keeps the fallback exit 1, never 0. A parent context cancelled
// from outside returns its own error, not 124.
func waitForRun(ctx context.Context, errW io.Writer, c *sdk.Client, runID uuid.UUID, timeout time.Duration) error {
	if timeout <= 0 {
		return errNonPositiveTimeout(timeout)
	}
	// Progress goes to stderr so `run --json` keeps stdout to a single object.
	fmt.Fprintf(errW, "waiting for run %s (timeout %s)\n", runID, timeout)
	deadline := time.Now().Add(timeout)
	waitCtx, cancel := context.WithDeadlineCause(ctx, deadline, errWaitTimeout)
	defer cancel()
	// The run's event stream wakes the poll below at each state change, so a start or an end is read when the
	// server announces it, not up to waitPollInterval later. The poll stays the only source of truth: a server
	// without the stream, a refused stream or a dropped one leaves the poll's own cadence.
	wake := make(chan struct{}, 1)
	feedCtx, stopFeed := context.WithCancel(waitCtx)
	feedDone := make(chan struct{})
	go func() {
		defer close(feedDone)
		_ = c.RunEvents(feedCtx, runID, 0, func(sdk.RunEvent) error {
			select {
			case wake <- struct{}{}:
			default:
			}
			return nil
		})
	}()
	defer func() { stopFeed(); <-feedDone }()
	consecutiveErrs := 0
	var lastState types.RunState
	lastAhead := -1
	for {
		run, err := c.GetRun(waitCtx, runID)
		if err != nil {
			if errors.Is(err, errSessionChanged) {
				return err // the command's sign-in changed: no later poll is sent, so none can succeed
			}
			if context.Cause(waitCtx) == errWaitTimeout {
				return &exitError{code: 124, err: fmt.Errorf("timed out after %s waiting for run %s (last state %s)", timeout, runID, lastState)}
			}
			// Tolerate transient poll blips (a CI stack mid-restart shouldn't
			// fail the pipeline); a persistent error still aborts fast.
			consecutiveErrs++
			if consecutiveErrs >= 5 {
				return fmt.Errorf("polling run %s failed %d times in a row: %w", runID, consecutiveErrs, err)
			}
		} else {
			consecutiveErrs = 0
			lastState = run.State
			lastAhead = reportQueuePlace(errW, run, lastAhead)
			if run.State.IsTerminal() {
				if sentence := queueEndSentence(run); sentence != "" {
					fmt.Fprintf(errW, "run %s finished: state %s\n  reason: %s\n", runID, run.State, sentence)
					return &exitError{code: 1, err: fmt.Errorf("run %s FAILED: %s", runID, sentence)}
				}
				return endOfRun(waitCtx, errW, c, runID, run)
			}
		}
		if time.Now().After(deadline) {
			return &exitError{code: 124, err: fmt.Errorf("timed out after %s waiting for run %s (last state %s)", timeout, runID, lastState)}
		}
		select {
		case <-waitCtx.Done():
			if context.Cause(waitCtx) == errWaitTimeout {
				return &exitError{code: 124, err: fmt.Errorf("timed out after %s waiting for run %s (last state %s)", timeout, runID, lastState)}
			}
			return ctx.Err()
		case <-wake:
		case <-time.After(waitPollInterval):
		}
	}
}

// reportQueuePlace says on stderr where a waiting run stands whenever its place changes, and returns
// the place last reported. A run that is not waiting leaves it unchanged.
func reportQueuePlace(w io.Writer, run types.AgentRun, last int) int {
	q := run.Queue
	if run.State != types.RunQueued || q == nil || q.Position == last {
		return last
	}
	fmt.Fprintf(w, "queued: %d ahead in pool %s; gives up %s\n", q.Position, q.PoolID, q.DeadlineAt.Format(time.RFC3339))
	return q.Position
}

// queueEndSentence is the sentence of a run the platform failed while it waited or before it started
// (queue_timeout, a changed profile or policy, a revoked portal, a deactivated account): no agent ran,
// so there is no agent exit code to read. "" for any other run.
func queueEndSentence(run types.AgentRun) string {
	if run.State != types.RunFailed || !types.RunEndReason(run.StatusReason).Valid() {
		return ""
	}
	return types.RunEndReason(run.StatusReason).Sentence()
}

// endOfRun reports how a run that reached a terminal state ended and returns the exit for it: nil for a
// COMPLETED run, the agent's own code for a FAILED one, and 2 for a lifecycle termination.
func endOfRun(waitCtx context.Context, errW io.Writer, c *sdk.Client, runID uuid.UUID, run types.AgentRun) error {
	code, known := agentExitCode(waitCtx, c, runID)
	if run.State == types.RunFailed && (!known || code == 0) {
		// The terminal state commits just before the run.complete audit write, and the event stream can wake this
		// read before the write lands. Read again every poll until the row appears, for up to completionWait. The
		// sleep ends at the deadline too; the read after it is then cut, and the fallback 1 below applies.
		giveUp := time.Now().Add(completionWait)
		for {
			select {
			case <-waitCtx.Done():
			case <-time.After(waitPollInterval):
			}
			code, known = agentExitCode(waitCtx, c, runID)
			if known || waitCtx.Err() != nil || !time.Now().Before(giveUp) {
				break
			}
		}
	}
	if known {
		fmt.Fprintf(errW, "run %s finished: state %s, agent exit code %d\n", runID, run.State, code)
	} else {
		fmt.Fprintf(errW, "run %s finished: state %s, no agent exit code recorded\n", runID, run.State)
	}
	switch run.State {
	case types.RunCompleted:
		return nil
	case types.RunFailed:
		// Surface WHY, not just the exit code — a dispatch/image-pull
		// failure has no agent exit and would otherwise read as an
		// opaque "FAILED (agent exit code 1)".
		// A reason that is only the exit code is left out: the line above and the error below already say it.
		if reason := runFailureReason(waitCtx, c, run); reason != "" && !(known && reason == fmt.Sprintf("exit code %d", code)) {
			fmt.Fprintf(errW, "  reason: %s\n", reason)
		}
		switch {
		case !known:
			return &exitError{code: 1, err: fmt.Errorf("run %s FAILED (no agent exit code recorded: its run.complete audit row did not appear while waiting for it; exiting 1)", runID)}
		case code == 0:
			return &exitError{code: 1, err: fmt.Errorf("run %s FAILED (agent exit code 0; exiting 1)", runID)}
		}
		return &exitError{code: code, err: fmt.Errorf("run %s FAILED (agent exit code %d)", runID, code)}
	default: // KILLED / STOPPED / ARCHIVED: lifecycle termination, not an agent result
		// A kill the platform made (a removed pool, a lifetime end) carries its reason.
		if sentence := types.RunEndReason(run.StatusReason).Sentence(); sentence != "" {
			fmt.Fprintf(errW, "  reason: %s\n", sentence)
			return &exitError{code: 2, err: fmt.Errorf("run %s terminated: %s: %s", runID, run.State, sentence)}
		}
		return &exitError{code: 2, err: fmt.Errorf("run %s terminated: %s", runID, run.State)}
	}
}

// agentExitCode reads the agent's real exit code from the last run.complete
// audit event. Best-effort: known is false when the event is missing or unparseable.
//
// action_prefix, not the whole trail: an unfiltered per-run read is CAPPED by
// the server (internal/api/audit.go's auditPerRunDefaultLimit, 1000 events,
// seq ASC) and run.complete is the newest event there is — so on any run that
// clears the cap the completion event fell off the page and every FAILED run
// reported the "missing/unreadable" fallback of 1 instead of the task's own
// code that docs/CI.md's taxonomy promises. The filter is applied server-side
// before the cap on BOTH store paths (handleQueryAudit's pager arm and its
// fetch-all fallback), so one bounded request always reaches it. The Action
// re-check below stays: it costs nothing and keeps this correct against a
// wardynd too old to know the parameter.
func agentExitCode(ctx context.Context, c *sdk.Client, runID uuid.UUID) (code int, known bool) {
	events, _, err := c.AuditEventsPage(ctx, runID, sdk.AuditFilter{ActionPrefix: "run.complete"})
	if err != nil {
		return 0, false
	}
	for _, e := range events {
		if e.Action != "run.complete" || len(e.Data) == 0 {
			continue
		}
		var d struct {
			ExitCode *int `json:"exit_code"`
		}
		if json.Unmarshal(e.Data, &d) == nil && d.ExitCode != nil {
			code, known = *d.ExitCode, true
		}
	}
	return code, known
}

// approvalScopePeek extracts the fields common to the several
// requested_scope JSON shapes (egressScope, apiKeyScope, gitPATScope,
// sshKeyScope all carry "host") without the CLI needing to know which kind it
// is decoding.
type approvalScopePeek struct {
	Host string `json:"host,omitempty"`
}

// approvalHoldHint renders the server's own hold projection (ApprovalRequest.Held
// and HeldUntil, from approval.Hold), so the CLI agrees with the console and the
// proxy for every hold kind and every first_use_hold_seconds, with no clock or
// window of its own. Empty for a row that is not held.
func approvalHoldHint(a types.ApprovalRequest) string {
	if !a.Held {
		return ""
	}
	if a.HeldUntil == nil {
		return "held"
	}
	if left := time.Until(*a.HeldUntil); left > 0 {
		return fmt.Sprintf("live hold, ~%ds left", int(left.Seconds()))
	}
	return "hold window ended"
}

// approvalHost extracts the "host" field from a's requested_scope, common to
// every scope kind except tool_call (which has none, and prints "").
func approvalHost(a types.ApprovalRequest) string {
	var s approvalScopePeek
	if json.Unmarshal(a.RequestedScope, &s) != nil {
		return ""
	}
	return s.Host
}

// approvalCmd groups the approval verbs: list and get read, approve and deny
// decide a single request.
func approvalCmd(client clientFn) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "approval",
		Short: "List, show, approve or deny approval requests",
	}
	var state string
	var runFilter string
	var asJSON bool
	var listLimit, listOffset int
	var waitingOnMe bool
	list := &cobra.Command{
		Use:   "list",
		Short: "List approval requests (optionally filtered by --state and/or --run, or --waiting-on-me)",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if waitingOnMe {
				return approvalListWaitingOnMe(cmd, client, asJSON)
			}
			runID, err := parseOptionalUUID(runFilter, "--run")
			if err != nil {
				return err
			}
			aps, truncated, err := client().ListApprovalsPage(cmd.Context(), types.ApprovalState(state), runID, listPageOptsAt(listLimit, listOffset)...)
			if err != nil {
				return err
			}
			warnListTruncated(cmd, truncated, "approval", len(aps), listOffset)
			if asJSON {
				return emitJSON(cmd.OutOrStdout(), aps)
			}
			tw := newTab(cmd.OutOrStdout())
			// SCOPE and HOLD are appended last, not inserted, so a script scraping
			// the first N columns by position is unaffected. SCOPE prints "" for a
			// still-PENDING row or a credential/tool_call approval — neither has a
			// decision scope (DecisionScope's own doc: empty means nobody has
			// decided yet). HOLD prints "" for anything the server does
			// not report as held — see approvalHoldHint.
			fmt.Fprintln(tw, "ID\tRUN\tKIND\tSTATE\tHOST\tREQUESTED\tSCOPE\tHOLD")
			for _, a := range aps {
				fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n",
					a.ID, short(a.RunID.String()), a.Kind, a.State, approvalHost(a),
					a.RequestedAt.Format(time.RFC3339), a.DecisionScope, approvalHoldHint(a))
			}
			return tw.Flush()
		},
	}
	list.Flags().StringVar(&state, "state", "", "filter by state (e.g. PENDING)")
	list.Flags().StringVar(&runFilter, "run", "", "filter to approvals on one run (server-side)")
	list.Flags().BoolVar(&asJSON, "json", false, "emit raw JSON")
	list.Flags().IntVar(&listLimit, "limit", 0, "max rows to return (0 = server default page)")
	list.Flags().IntVar(&listOffset, "offset", 0, "skip this many rows (page forward past a truncated list)")
	list.Flags().BoolVar(&waitingOnMe, "waiting-on-me", false, "only the pending approvals you may decide now (takes no other filter)")
	list.MarkFlagsMutuallyExclusive("waiting-on-me", "state")
	list.MarkFlagsMutuallyExclusive("waiting-on-me", "run")
	list.MarkFlagsMutuallyExclusive("waiting-on-me", "limit")
	list.MarkFlagsMutuallyExclusive("waiting-on-me", "offset")
	cmd.AddCommand(list)

	// approvalScanPage is the page size `approval get` scans a run with. It
	// matches the server's own default page (defaultListLimit, well under
	// maxListLimit=1000), and asking for it EXPLICITLY is what makes the next
	// page reachable at all — offset only advances if the request carries one.
	const approvalScanPage = 200

	// get has no server-side counterpart (the human/admin API has no GET
	// /approvals/{id} — only the sandbox-internal lane does) so it scopes a
	// list-by-run call to one ID client-side. --run is required for exactly
	// that reason: without it there is no server filter to reuse and this
	// would have to fetch every approval in the deployment to find one.
	var getRun string
	var getJSON bool
	get := &cobra.Command{
		Use:   "get <approval-id> --run <run-id>",
		Short: "Show one approval request (looked up within --run's approvals)",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			apID, err := uuid.Parse(args[0])
			if err != nil {
				return fmt.Errorf("invalid approval id %q: %w", args[0], err)
			}
			if getRun == "" {
				return errors.New("--run is required: the API has no get-by-id lookup, so `approval get` scans one run's approvals")
			}
			runID, err := uuid.Parse(getRun)
			if err != nil {
				return fmt.Errorf("invalid --run %q: %w", getRun, err)
			}
			// PAGE, don't peek: an unparameterised list is one server-default
			// page (200), so an approval past it read as "not found" — a
			// long-running run with a busy egress lane passes 200 easily.
			c := client()
			for offset := 0; ; offset += approvalScanPage {
				aps, err := c.ListApprovals(cmd.Context(), "", runID, sdk.ListOpts{Limit: approvalScanPage, Offset: offset})
				if err != nil {
					return err
				}
				for _, a := range aps {
					if a.ID != apID {
						continue
					}
					if getJSON {
						return emitJSON(cmd.OutOrStdout(), a)
					}
					fmt.Fprintf(cmd.OutOrStdout(), "ID:        %s\nRUN:       %s\nKIND:      %s\nSTATE:     %s\nHOST:      %s\nREQUESTED: %s\nSCOPE:     %s\nHOLD:      %s\n",
						a.ID, a.RunID, a.Kind, a.State, approvalHost(a),
						a.RequestedAt.Format(time.RFC3339), a.DecisionScope, approvalHoldHint(a))
					printMCPCall(cmd.OutOrStdout(), a)
					return nil
				}
				if len(aps) < approvalScanPage {
					break // a short page is the last page
				}
			}
			return fmt.Errorf("approval %s not found on run %s", apID, runID)
		},
	}
	get.Flags().StringVar(&getRun, "run", "", "run ID to search (required)")
	get.Flags().BoolVar(&getJSON, "json", false, "emit raw JSON")
	cmd.AddCommand(get,
		approvalDecisionCmd(client, "approve", "Approve a pending approval request", (*sdk.Client).Approve),
		approvalDecisionCmd(client, "deny", "Deny a pending approval request", (*sdk.Client).Deny))
	return subcommandGroup(cmd)
}

// parseOptionalUUID parses raw as a uuid.UUID, returning uuid.Nil when raw is
// empty (an unset filter flag) instead of erroring.
func parseOptionalUUID(raw, flagName string) (uuid.UUID, error) {
	if raw == "" {
		return uuid.Nil, nil
	}
	id, err := uuid.Parse(raw)
	if err != nil {
		return uuid.Nil, fmt.Errorf("invalid %s %q: %w", flagName, raw, err)
	}
	return id, nil
}

// approvalDecisionCmd builds the approve/deny command. The two decisions are
// one operation with a different verb (the domain layer already models it that
// way: approval.Decide's ApprovalDecision.State is just APPROVED vs DENIED), so
// they share one body. decide is an unbound method expression — client() must
// resolve INSIDE RunE, after the persistent --url/--token flags are parsed.
// Its variadic sdk.DecisionOpts tail matches what (*sdk.Client).Approve and
// .Deny actually are as method expressions; RunE always passes exactly one.
func approvalDecisionCmd(client clientFn, verb, short string,
	decide func(*sdk.Client, context.Context, uuid.UUID, string, ...sdk.DecisionOpts) (types.ApprovalRequest, error),
) *cobra.Command {
	var reason, scope, until string
	cmd := &cobra.Command{
		Use:   verb + " <approval-id>",
		Short: short,
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			id, err := parseID("approval", args[0])
			if err != nil {
				return err
			}
			if err := checkReasonLength(reason); err != nil {
				return err
			}
			opts := sdk.DecisionOpts{Scope: types.ApprovalScope(scope)}
			if until != "" {
				t, err := parseDecisionUntil(until)
				if err != nil {
					return err
				}
				opts.Until = &t
			}
			ap, err := decide(client(), cmd.Context(), id, reason, opts)
			if err != nil {
				return err
			}
			fmt.Fprintf(cmd.OutOrStdout(), "approval %s -> %s\n", ap.ID, ap.State)
			return nil
		},
	}
	cmd.Flags().StringVar(&reason, "reason", "", "reason recorded in the audit trail")
	cmd.Flags().StringVar(&scope, "scope", "",
		"decision scope: once|run|until|always on an egress_domain approval (default run — today's behavior), run on a CREDENTIAL approval for a per-run git_pat lease (approve once, re-mintable for the run), or run, or once on a host rule hold whose proxy accepts once. Rejected otherwise")
	cmd.Flags().StringVar(&until, "until", "",
		"expiry for --scope=until: a duration (e.g. 2h) or an RFC3339 timestamp; requires --scope=until, rejected otherwise")
	return cmd
}

// maxReasonLen is the longest --reason the server records, in characters (maxGovernanceRejectReasonLen).
const maxReasonLen = 512

// checkReasonLength refuses an over-long --reason before the request, instead of at the server's 400.
func checkReasonLength(reason string) error {
	if n := utf8.RuneCountInString(reason); n > maxReasonLen {
		return fmt.Errorf("--reason is %d characters; at most %d are recorded", n, maxReasonLen)
	}
	return nil
}

// parseDecisionUntil parses --until as either a duration relative to now
// (e.g. "2h") or an absolute RFC3339 timestamp, matching what
// decision_expires_at accepts on the wire either way.
func parseDecisionUntil(s string) (time.Time, error) {
	if d, err := time.ParseDuration(s); err == nil {
		return time.Now().Add(d), nil
	}
	t, err := time.Parse(time.RFC3339, s)
	if err != nil {
		return time.Time{}, fmt.Errorf("--until %q is not a duration (e.g. 2h) or an RFC3339 timestamp", s)
	}
	return t, nil
}

// logTail follows a run's audit-event stream across repeated polls for
// runLogsCmd. What it keeps is the set of events already printed, never a
// position: a time filter misses an event the daemon stored late (a spooled
// event keeps the time it was stamped with), and an offset into the trail runs
// ahead when retention drops its oldest rows between polls and skips the next
// event for good. Each poll instead reads the trail newest first, which only
// ever gains rows at the front and loses them at the far end, and stops at the
// first event it printed before: everything past that point is older and was
// printed with it.
// It keeps the newest logTailSeenMax printed ids: the trail is read newest first and only gains rows at the front, so the newest event printed is always among them, and a long follow stays bounded.
type logTail struct {
	seen  map[uuid.UUID]bool
	order []uuid.UUID // seen's ids, oldest printed first
}

// logTailSeenMax is how many printed ids a follow keeps: the server's per-run page cap.
const logTailSeenMax = 1000

// logFetch reads one page of a run's audit trail newest first, from offset events in.
type logFetch func(offset int) (page []types.AuditEvent, truncated bool, err error)

// poll returns the events no earlier poll returned, oldest first, and marks them. A truncated page is the
// server's per-run cap (1000 events), not the end of the trail: it pages on until it reaches an event it has
// seen or the end of the trail. An event that appears on two pages because rows were appended between them is
// returned once.
func (t *logTail) poll(fetch logFetch) ([]types.AuditEvent, error) {
	if t.seen == nil {
		t.seen = map[uuid.UUID]bool{}
	}
	var fresh []types.AuditEvent // newest first
	got := map[uuid.UUID]bool{}
	for offset := 0; ; {
		page, truncated, err := fetch(offset)
		if err != nil {
			return nil, err
		}
		reached := false
		for _, e := range page {
			if t.seen[e.ID] {
				reached = true
				break
			}
			if !got[e.ID] {
				got[e.ID] = true
				fresh = append(fresh, e)
			}
		}
		if reached || !truncated || len(page) == 0 {
			break
		}
		offset += len(page)
	}
	slices.Reverse(fresh)
	for _, e := range fresh {
		t.seen[e.ID] = true
		t.order = append(t.order, e.ID)
	}
	if over := len(t.order) - logTailSeenMax; over > 0 {
		for _, id := range t.order[:over] {
			delete(t.seen, id)
		}
		t.order = slices.Clone(t.order[over:])
	}
	return fresh, nil
}

// logLine renders one audit event as a single human-readable log line.
func logLine(e types.AuditEvent) string {
	line := fmt.Sprintf("%s %-24s %s", e.Time.Format(time.RFC3339), e.Action, e.Outcome)
	if len(e.Data) > 0 && string(e.Data) != "null" {
		line += " " + string(e.Data)
	}
	return line
}

// runLogsCmd (`wardyn run logs`) tails a run's audit-event trail as a live, human-readable log
// stream: a batch/headless run's live progress is otherwise unreachable from
// the CLI (`attach` opens a SEPARATE interactive exec, not a tail of the
// agent — see Runner.Attach's doc; `run --wait` only polls terminal state,
// printing nothing in between).
//
// This reads the audit-event pipeline: every line is a real audited action,
// not raw process bytes. A run's kept stdout/stderr is `wardyn run output`.
func runLogsCmd(client clientFn) *cobra.Command {
	var follow bool
	var interval time.Duration
	cmd := &cobra.Command{
		Use:   "logs <run-id>",
		Short: "Tail a run's audit-event trail (progress, not raw agent stdout — see --help)",
		Long: `Tail a run's audit-event trail: dispatch, egress decisions, credential mints,
and completion, printed as they happen.

This is NOT the agent's raw stdout/stderr; for that, see 'wardyn run output'.
It is the live-progress signal the CLI has: a
batch run's own audit trail, which is exactly what --wait's terminal
"reason:" line already reads from, just streamed as it's written instead of
only at the end.`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			id, err := parseID("run", args[0])
			if err != nil {
				return err
			}
			if interval <= 0 {
				interval = logsInterval // a zero or negative interval would poll the daemon in a tight loop
			}
			c := client()
			// GetRun FIRST, in BOTH modes: an unknown/typo'd id 404s here and an
			// unauthorized caller 401/403s, while the audit endpoint happily
			// answers 200 [] for either — without this check, --follow=false
			// would print nothing and exit 0 for a run that does not exist.
			if _, err := c.GetRun(cmd.Context(), id); err != nil {
				return err
			}
			if follow {
				if err := checkFollowServer(cmd.Context(), c); err != nil {
					return err
				}
			}
			var tail logTail
			// Polls taken AFTER the run was first seen terminal. The completion
			// watcher flips the state BEFORE finalizeRunTail writes run.complete,
			// and the revoke/teardown audits land after that again — so stopping
			// on the first terminal read drops the completion line this command
			// promises. Bounded: two extra polls, and it stops as soon as one
			// comes back with nothing new.
			drains := 0
			wait := interval
			for later := false; ; later = true {
				newEvents, err := tail.poll(func(offset int) ([]types.AuditEvent, bool, error) {
					return c.AuditEventsPage(cmd.Context(), id, sdk.AuditFilter{Order: "desc"}, logsPage(later, offset))
				})
				if err != nil {
					return err
				}
				for _, e := range newEvents {
					fmt.Fprintln(cmd.OutOrStdout(), logLine(e))
				}
				fresh := len(newEvents)
				if !follow {
					return nil
				}
				run, err := c.GetRun(cmd.Context(), id)
				if err != nil {
					return err
				}
				if run.State.IsTerminal() {
					if drains >= 2 || (drains > 0 && fresh == 0) {
						return nil
					}
					drains++
				}
				// A quiet run is read less often (logsMaxInterval at most); anything new, or its end, returns to --interval.
				wait = nextLogsWait(wait, interval, fresh, run.State.IsTerminal())
				if err := logsSleep(cmd.Context(), wait); err != nil {
					return err
				}
			}
		},
	}
	cmd.Flags().BoolVarP(&follow, "follow", "f", true, "keep polling until the run reaches a terminal state (like tail -f)")
	cmd.Flags().DurationVar(&interval, "interval", logsInterval, "poll interval while following; a quiet run is read less often, up to every 10s")
	return cmd
}

// logsInterval is run logs' poll interval when --interval is unset, zero or negative.
const logsInterval = 2 * time.Second

// listPageOpts turns a --limit flag into the SDK's variadic ListOpts: limit<=0
// sends nothing (the server applies its default page, preserving the prior
// unparameterised output), a positive limit is passed through.
// warnListTruncated surfaces the server's X-Wardyn-Truncated signal the way
// `wardyn audit` already does, and for the same reason: without it a truncated
// list is byte-identical to a complete one — exit 0, nothing on stderr, no
// marker in --json — so a caller cannot tell "this is everything" from "this is
// page 1 of more". The SDK's package doc named that header as the pagination
// contract for the list endpoints while only the audit method honoured it.
//
// The SENTENCE deliberately mirrors auditCmd's, noun swapped and nothing else:
// these are one family of warning, and an operator who has learned to act on
// one should not have to read the other. That is also why --offset exists on
// these commands at all — a warning that names a remedy the command does not
// have is worse than none, so the flag was added with the message rather than
// the message softened to fit.
//
// STDERR, never stdout: --json output keeps the plain array shape existing
// scripts (scripts/ci-run.sh and friends) already parse.
func warnListTruncated(cmd *cobra.Command, truncated bool, kind string, shown, offset int) {
	if !truncated {
		return
	}
	fmt.Fprintf(cmd.ErrOrStderr(),
		"warning: %s list truncated at %d row(s); page forward with --offset=%d (or a larger --limit) to reach the rest\n",
		kind, shown, offset+shown)
}

// listPageOptsAt turns --limit and --offset into the SDK's variadic ListOpts.
// Both unset sends nothing, so the server applies its default page and the
// output is byte-identical to the unparameterised call it replaced.
//
// This is the one way to page a list: every list command carries --offset, so
// none of them can truncate silently at exit 0 with nothing on stderr.
func listPageOptsAt(limit, offset int) []sdk.ListOpts {
	if limit <= 0 && offset <= 0 {
		return nil
	}
	return []sdk.ListOpts{{Limit: limit, Offset: offset}}
}

// emitJSON writes v to w as indented JSON (the CLI's --json output shape).
// Callers pass cmd.OutOrStdout() so output is captured wherever the caller
// redirected it (cobra's SetOut in tests, a pipe, a file) instead of always
// landing on the process's own standard output (#200).
func emitJSON(w io.Writer, v any) error {
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	return enc.Encode(v)
}

// newTab returns a tabwriter over w. Callers pass cmd.OutOrStdout() for the
// same reason emitJSON does (#200).
func newTab(w io.Writer) *tabwriter.Writer {
	return tabwriter.NewWriter(w, 0, 4, 2, ' ', 0)
}

// short truncates an id-like string to its first segment for table density.
//
// Use it ONLY for columns that are context, never for the id a subcommand will
// ask for back. Truncating an ACTIONABLE id breaks the obvious `list` → copy →
// `kill`/`approve` flow: the commands parse a full UUID and reject 8 chars with
// "invalid UUID length: 8". So the ID column of runs/approvals/policies prints in
// full, and short() is left for the likes of an approval's RUN column or an audit
// target, which nothing takes as an argument.
func short(s string) string {
	if len(s) > 8 {
		return s[:8]
	}
	return s
}
