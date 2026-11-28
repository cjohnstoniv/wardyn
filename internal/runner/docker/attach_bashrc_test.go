// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package docker

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

// attachBashrcPath resolves deploy/images/common/attach-bashrc.sh relative to
// this package (go test's working directory is always the package dir). It is
// baked in as /home/agent/.bashrc by every agent image, and attachShell's
// tmux→bash chain (session.go) is what sources it.
const attachBashrcPath = "../../../deploy/images/common/attach-bashrc.sh"

// runAttachShell sources the REAL attach-bashrc.sh in an interactive bash with
// HOME pointed at a scratch dir and a fake agent CLI first on PATH, then
// returns how many times that fake was invoked. Deliberately runs the actual
// script rather than pattern-matching its source: the branch under test is
// shell, so only a shell can prove it.
func runAttachShell(t *testing.T, home, binDir string, env ...string) int {
	t.Helper()
	calls, _ := runAttachShellOut(t, home, binDir, 0, env...)
	return len(calls)
}

// runAttachShellOut is runAttachShell returning what the fake agent recorded (its working
// directory per start) and the shell's own output. A non-zero timeout kills a shell that is
// still waiting, so a regression to a long wait fails in seconds instead of minutes.
func runAttachShellOut(t *testing.T, home, binDir string, timeout time.Duration, env ...string) (calls []string, out string) {
	t.Helper()
	ctx := context.Background()
	if timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}
	cmd := exec.CommandContext(ctx, "bash", "-i", "-c", "true")
	cmd.Env = append(os.Environ(),
		append([]string{
			"HOME=" + home,
			"PATH=" + binDir + string(os.PathListSeparator) + os.Getenv("PATH"),
			// Keep the workspace-wait branch out of the picture: no WARDYN_REPOS
			// and no ~/.wardyn/workdir means it is skipped entirely.
			"WARDYN_REPOS=",
			"WARDYN_REPO_URL=",
		}, env...)...)
	b, err := cmd.CombinedOutput()
	out = string(b)
	if err != nil {
		// bash -i without a tty warns about job control on some hosts but still
		// sources .bashrc; only a hard failure with no output is fatal.
		if len(b) == 0 {
			t.Fatalf("interactive bash failed: %v", err)
		}
	}
	rec, readErr := os.ReadFile(filepath.Join(home, "calls.log"))
	if readErr != nil {
		return nil, out
	}
	return strings.Fields(strings.TrimSpace(string(rec))), out
}

// newAttachHome lays out a scratch $HOME carrying the real attach-bashrc.sh as
// ~/.bashrc, plus a fake `claude` on PATH that records each invocation.
func newAttachHome(t *testing.T) (home, binDir string) {
	t.Helper()
	src, err := filepath.Abs(attachBashrcPath)
	if err != nil {
		t.Fatalf("resolve attach-bashrc.sh path: %v", err)
	}
	body, err := os.ReadFile(src)
	if err != nil {
		t.Fatalf("attach-bashrc.sh not found at %s: %v", src, err)
	}
	home = t.TempDir()
	if err := os.WriteFile(filepath.Join(home, ".bashrc"), body, 0o644); err != nil {
		t.Fatalf("write .bashrc: %v", err)
	}
	binDir = t.TempDir()
	fake := "#!/bin/sh\necho \"$PWD\" >> \"$HOME/calls.log\"\n"
	if err := os.WriteFile(filepath.Join(binDir, "claude"), []byte(fake), 0o755); err != nil {
		t.Fatalf("write fake claude: %v", err)
	}
	return home, binDir
}

// TestAttachBashrc_StartsAgentOnceWhenRequested pins the interactive_start
// contract end to end on the shell side: WARDYN_INTERACTIVE_START=agent (set by
// applyDispatchModeEnv, inherited by the attach exec from the container's env)
// launches the image's agent CLI, and the ~/.wardyn/agent-started marker keeps
// it to the FIRST shell — the tmux windows and panes a human opens afterwards
// get a plain prompt, not a second agent.
func TestAttachBashrc_StartsAgentOnceWhenRequested(t *testing.T) {
	home, binDir := newAttachHome(t)
	_, finish := attachPrep(t, home)
	finish() // the attach comes after agent-run --idle's prep, as it does once the sandbox is up

	if got := runAttachShell(t, home, binDir, "WARDYN_INTERACTIVE_START=agent"); got != 1 {
		t.Fatalf("first attach shell: agent CLI ran %d times, want 1", got)
	}
	if got := runAttachShell(t, home, binDir, "WARDYN_INTERACTIVE_START=agent"); got != 1 {
		t.Fatalf("second shell in the same sandbox: agent CLI ran %d times total, want 1 (the marker must suppress it)", got)
	}
}

// TestAttachBashrc_NoAgentWithoutRequest is the other half: the default
// interactive run (interactive_start unset or "shell") never puts the env var
// on the sandbox, so the attach shell stays a bare shell. This is the
// long-standing behavior and must not change by accident.
func TestAttachBashrc_NoAgentWithoutRequest(t *testing.T) {
	home, binDir := newAttachHome(t)

	if got := runAttachShell(t, home, binDir); got != 0 {
		t.Fatalf("attach shell with no interactive_start: agent CLI ran %d times, want 0", got)
	}
	if got := runAttachShell(t, home, binDir, "WARDYN_INTERACTIVE_START=shell"); got != 0 {
		t.Fatalf("attach shell with interactive_start=shell: agent CLI ran %d times, want 0", got)
	}
}

// attachPrep lays out what agent-run --idle leaves for the attach shell: the resolved workspace
// directory, then (LAST) the prep-done marker.
func attachPrep(t *testing.T, home string) (workdir string, finish func()) {
	t.Helper()
	workdir = t.TempDir()
	return workdir, func() {
		_ = os.MkdirAll(filepath.Join(home, ".wardyn"), 0o755)
		_ = os.WriteFile(filepath.Join(home, ".wardyn", "workdir"), []byte(workdir), 0o644)
		_ = os.WriteFile(filepath.Join(home, ".wardyn", "prep-done"), nil, 0o644)
	}
}

// liveIdle starts a process standing in for agent-run --idle (the attach shell asks whether it is
// still running) and returns its pid.
func liveIdle(t *testing.T) string {
	t.Helper()
	cmd := exec.Command("sleep", "60")
	if err := cmd.Start(); err != nil {
		t.Fatalf("start idle stand-in: %v", err)
	}
	t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })
	return strconv.Itoa(cmd.Process.Pid)
}

// TestAttachBashrc_StartFolderRunWaitsForPrep pins the second path of the wait: a run with a
// WARDYN_START_FOLDER and no repos has no WARDYN_REPOS to key on, so a first attach before prep wrote
// ~/.wardyn/workdir skipped the wait and started the agent outside the chosen folder.
func TestAttachBashrc_StartFolderRunWaitsForPrep(t *testing.T) {
	home, binDir := newAttachHome(t)
	workdir, finish := attachPrep(t, home)
	idle := liveIdle(t)
	time.AfterFunc(1500*time.Millisecond, finish)

	calls, out := runAttachShellOut(t, home, binDir, 30*time.Second,
		"WARDYN_INTERACTIVE_START=agent", "WARDYN_START_FOLDER=/work/sub", "WARDYN_IDLE_PID="+idle)
	if len(calls) != 1 || calls[0] != workdir {
		t.Fatalf("agent started in %v, want exactly once in the prepared workspace %s; output: %s", calls, workdir, out)
	}
}

// TestAttachBashrc_AgentWaitsForPrepWithNoRepo: a run with no repo and no start folder still has its
// agent's setup written by prep (its onboarding state, the MITM CA, the AWS SSO profile). On Kubernetes the
// agent container starts beside its proxy and waits for it, so the console's first attach can come before
// that prep; the agent started then came up on Claude Code's first-run theme picker instead of the trust
// prompt. The attach that starts the agent now waits for prep-done, then starts it once, in the workspace.
func TestAttachBashrc_AgentWaitsForPrepWithNoRepo(t *testing.T) {
	home, binDir := newAttachHome(t)
	workdir, finish := attachPrep(t, home)
	idle := liveIdle(t)
	prepped := make(chan struct{})
	time.AfterFunc(1500*time.Millisecond, func() {
		finish()
		close(prepped)
	})

	calls, out := runAttachShellOut(t, home, binDir, 30*time.Second,
		"WARDYN_INTERACTIVE_START=agent", "WARDYN_IDLE_PID="+idle)
	select {
	case <-prepped:
	default:
		t.Fatalf("the shell returned before prep finished; agent starts %v; output: %s", calls, out)
	}
	if len(calls) != 1 || calls[0] != workdir {
		t.Fatalf("agent started in %v, want exactly once in the prepared workspace %s; output: %s", calls, workdir, out)
	}

	// No agent requested: a run with nothing to prepare still never waits.
	home2, binDir2 := newAttachHome(t)
	calls, out = runAttachShellOut(t, home2, binDir2, 5*time.Second, "WARDYN_IDLE_PID="+idle)
	if len(calls) != 0 || strings.Contains(out, "Preparing") {
		t.Fatalf("an attach that starts no agent waited or started one (%v); output: %s", calls, out)
	}
}

// TestAttachBashrc_NoRepoPrepGoneDoesNotStartAgent: with no repo, an idle process gone before prep-done
// leaves the agent unstarted too, and the shell does not point at a clone that never existed.
func TestAttachBashrc_NoRepoPrepGoneDoesNotStartAgent(t *testing.T) {
	home, binDir := newAttachHome(t)
	dead := exec.Command("true")
	if err := dead.Run(); err != nil {
		t.Fatalf("run idle stand-in: %v", err)
	}

	calls, out := runAttachShellOut(t, home, binDir, 30*time.Second,
		"WARDYN_INTERACTIVE_START=agent", "WARDYN_IDLE_PID="+strconv.Itoa(dead.Process.Pid))
	if len(calls) != 0 {
		t.Fatalf("agent started %v although preparation never finished", calls)
	}
	if !strings.Contains(out, "ended without finishing") || strings.Contains(out, "failed clone") {
		t.Fatalf("the shell did not say preparation ended, or blamed a clone; output: %s", out)
	}
}

// TestAttachBashrc_PrepGoneDoesNotStartAgent pins the bound of the wait: it is the idle process still
// running, not a clock. With that process gone and no prep-done (the clone never finished), the shell
// says so at once and does not start the agent over a half-cloned tree; a 120 s cap used to do exactly
// that on a slow clone.
func TestAttachBashrc_PrepGoneDoesNotStartAgent(t *testing.T) {
	home, binDir := newAttachHome(t)
	dead := exec.Command("true")
	if err := dead.Run(); err != nil {
		t.Fatalf("run idle stand-in: %v", err)
	}

	calls, out := runAttachShellOut(t, home, binDir, 30*time.Second,
		"WARDYN_INTERACTIVE_START=agent", "WARDYN_REPOS=https://example.invalid/r.git", "WARDYN_IDLE_PID="+strconv.Itoa(dead.Process.Pid))
	if len(calls) != 0 {
		t.Fatalf("agent started %v although preparation never finished", calls)
	}
	if !strings.Contains(out, "ended without finishing") {
		t.Fatalf("the shell did not say preparation ended without finishing; output: %s", out)
	}
}

// TestAttachBashrc_SlowPrepStillStartsAgentInWorkspace is the counterweight: preparation that takes a
// while but completes is waited for, and the agent starts in the workspace.
func TestAttachBashrc_SlowPrepStillStartsAgentInWorkspace(t *testing.T) {
	home, binDir := newAttachHome(t)
	workdir, finish := attachPrep(t, home)
	idle := liveIdle(t)
	time.AfterFunc(2*time.Second, finish)

	calls, out := runAttachShellOut(t, home, binDir, 30*time.Second,
		"WARDYN_INTERACTIVE_START=agent", "WARDYN_REPOS=https://example.invalid/r.git", "WARDYN_IDLE_PID="+idle)
	if len(calls) != 1 || calls[0] != workdir {
		t.Fatalf("agent started in %v, want exactly once in %s; output: %s", calls, workdir, out)
	}
}

// TestPrepWaits_CheckFiveTimesASecond: the two loops that wait for workspace preparation (the attach shell's and the
// agent runner's) look five times a second, falling back to a whole second where sleep takes whole seconds only.
func TestPrepWaits_CheckFiveTimesASecond(t *testing.T) {
	for _, path := range []string{attachBashrcPath, "../../../deploy/images/common/agent-run-lib.sh"} {
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		found := false
		for _, line := range strings.Split(string(raw), "\n") {
			if !strings.Contains(line, `.wardyn/prep-done" ]`) || !strings.Contains(line, "kill -0") {
				continue
			}
			found = true
			if !strings.Contains(line, "do sleep 0.2 2>/dev/null || sleep 1; done") {
				t.Errorf("%s: the prep wait is %q; want it to sleep 0.2 s, or 1 s where that is refused", path, strings.TrimSpace(line))
			}
		}
		if !found {
			t.Errorf("%s: no prep wait loop found", path)
		}
		if strings.Contains(string(raw), "kill -0") {
			for _, line := range strings.Split(string(raw), "\n") {
				if strings.Contains(line, "kill -0") && strings.Contains(line, "do sleep 1; done") {
					t.Errorf("%s: a kill -0 loop still sleeps a whole second: %q", path, strings.TrimSpace(line))
				}
			}
		}
	}
}

// raceMkdirShim stands in for mkdir on PATH. It makes the directory for real, tells the test it has
// arrived, then waits for the test's go-ahead, so two shells are both held at the marker line until
// both are there; each arrival is exactly one byte, so two bytes mean two distinct shells. The wait is bounded (read -t): a missed rendezvous ends the shim by itself.
const raceMkdirShim = `#!/bin/bash
PATH=/usr/bin:/bin mkdir "$@"
printf x > "$RACE_DIR/arrive"
read -t 20 _ < "$RACE_DIR/go"
`

// raceTwoShells sources the attach script, as written in script, in two interactive shells over one
// HOME at the same moment and returns how many times the fake agent CLI started. A FIFO rendezvous
// in the mkdir shim holds both shells at the marker line until both have reached it; if they do not
// both arrive in time the test fails, and every wait ends by timeout, so nothing here can hang.
func raceTwoShells(t *testing.T, script string) int {
	t.Helper()
	home, binDir := newAttachHome(t)
	if err := os.WriteFile(filepath.Join(home, ".bashrc"), []byte(script), 0o644); err != nil {
		t.Fatal(err)
	}
	_, finish := attachPrep(t, home)
	finish()
	raceDir := t.TempDir()
	for _, name := range []string{"arrive", "go"} {
		if out, err := exec.Command("mkfifo", filepath.Join(raceDir, name)).CombinedOutput(); err != nil {
			t.Fatalf("mkfifo %s: %v: %s", name, err, out)
		}
	}
	if err := os.WriteFile(filepath.Join(binDir, "mkdir"), []byte(raceMkdirShim), 0o755); err != nil {
		t.Fatal(err)
	}
	// Read-write opens never block, and these stay open until the shells are gone, so no shim ever
	// blocks opening a FIFO that has no other end.
	arrive, err := os.OpenFile(filepath.Join(raceDir, "arrive"), os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer arrive.Close()
	release, err := os.OpenFile(filepath.Join(raceDir, "go"), os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer release.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 40*time.Second)
	defer cancel()
	var cmds []*exec.Cmd
	for range 2 {
		cmd := exec.CommandContext(ctx, "bash", "-i", "-c", "true")
		cmd.Env = append(os.Environ(), "HOME="+home, "PATH="+binDir+string(os.PathListSeparator)+os.Getenv("PATH"),
			"WARDYN_REPOS=", "WARDYN_REPO_URL=", "WARDYN_INTERACTIVE_START=agent", "RACE_DIR="+raceDir)
		// A shim blocked on a FIFO can hold the output pipe after its shell is killed; do not wait on it.
		cmd.WaitDelay = 3 * time.Second
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		cmds = append(cmds, cmd)
	}
	arrived := make(chan int, 1)
	go func() {
		buf := make([]byte, 2)
		n := 0
		for n < 2 {
			k, err := arrive.Read(buf[:2-n])
			if err != nil {
				break
			}
			n += k
		}
		arrived <- n
	}()
	rendezvous := false
	select {
	case n := <-arrived:
		rendezvous = n == 2
	case <-time.After(20 * time.Second):
	}
	if rendezvous {
		_, _ = release.WriteString("\n\n")
	} else {
		cancel()
	}
	var waitErrs []error
	for _, c := range cmds {
		if err := c.Wait(); err != nil {
			waitErrs = append(waitErrs, err)
		}
	}
	if !rendezvous {
		t.Fatal("the two shells did not both reach the marker line: the race was not set up")
	}
	if len(waitErrs) > 0 {
		t.Fatalf("a shell did not end cleanly: %v", waitErrs)
	}
	rec, err := os.ReadFile(filepath.Join(home, "calls.log"))
	if err != nil {
		return 0
	}
	return len(strings.Fields(string(rec)))
}

// TestAttachBashrc_SimultaneousPanesStartAgentOnce: two panes opened while the sandbox is still
// preparing both reach the marker line before either has created the marker. Only one may start the CLI.
func TestAttachBashrc_SimultaneousPanesStartAgentOnce(t *testing.T) {
	body, err := os.ReadFile(attachBashrcPath)
	if err != nil {
		t.Fatal(err)
	}
	if got := raceTwoShells(t, string(body)); got != 1 {
		t.Fatalf("two simultaneous shells: agent CLI ran %d times, want 1", got)
	}
}

// TestAttachBashrc_RaceHarnessSeesTheOldRace is the negative control: the same harness over the
// script as it was before the exclusive create (test then plain create) must start the CLI twice.
// Without it a passing race test could be a harness that never races.
func TestAttachBashrc_RaceHarnessSeesTheOldRace(t *testing.T) {
	body, err := os.ReadFile(attachBashrcPath)
	if err != nil {
		t.Fatal(err)
	}
	start := strings.Index(string(body), `if [ "${WARDYN_INTERACTIVE_START:-}" = "agent" ] && [ -z "$_prep_gone" ]; then`)
	end := strings.Index(string(body), `if ( set -C; : > "$HOME/.wardyn/agent-started" ) 2>/dev/null; then`)
	if start < 0 || end < start {
		t.Fatal("the exclusive-create block was not found in attach-bashrc.sh; update this control with it")
	}
	endLine := end + strings.Index(string(body)[end:], "\n") + 1
	// The old three lines, then a no-op `if` so the block's closing fi still pairs.
	oldHead := `if [ "${WARDYN_INTERACTIVE_START:-}" = "agent" ] && [ -z "$_prep_gone" ] && [ ! -e "$HOME/.wardyn/agent-started" ]; then
  mkdir -p "$HOME/.wardyn" 2>/dev/null
  : > "$HOME/.wardyn/agent-started" 2>/dev/null
  if true; then
`
	old := string(body)[:start] + oldHead + string(body)[endLine:]
	if got := raceTwoShells(t, old); got != 2 {
		t.Fatalf("two simultaneous shells on the old script: agent CLI ran %d times, want 2 (the harness must show the race)", got)
	}
}
