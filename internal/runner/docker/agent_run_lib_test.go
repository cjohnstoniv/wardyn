// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

//go:build docker

package docker

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/cjohnstoniv/wardyn/internal/movefs"
	"github.com/cjohnstoniv/wardyn/internal/movepack"
)

// agentRunLibPath resolves deploy/images/common/agent-run-lib.sh relative to
// this package (go test's working directory is always the package dir).
const agentRunLibPath = "../../../deploy/images/common/agent-run-lib.sh"

// TestAgentRunLib_MakeToolchainDirsCreatesGOTMPDIR is the shell-level sibling
// of TestAttach_OpensInteractiveShellNotTrackedAsAgentExec's GOTMPDIR pin: the
// attach shell's inline guard (session.go's attachShell) and agent-run-lib.sh's
// make_toolchain_dirs are the SAME contract on two runtime paths — this run
// actually sources the real script and calls the real function (no daemon
// needed, so it stays cheap), proving it creates GOTMPDIR rather than merely
// pattern-matching the guard's source text.
func TestAgentRunLib_MakeToolchainDirsCreatesGOTMPDIR(t *testing.T) {
	libPath, err := filepath.Abs(agentRunLibPath)
	if err != nil {
		t.Fatalf("resolve agent-run-lib.sh path: %v", err)
	}
	if _, err := os.Stat(libPath); err != nil {
		t.Fatalf("agent-run-lib.sh not found at %s: %v", libPath, err)
	}
	target := filepath.Join(t.TempDir(), "gotmp")

	// "$0" absorbs bash -c's own script-name slot so $1/$2 are libPath/target,
	// never the -c string itself.
	out, err := exec.Command("bash", "-c",
		`set -euo pipefail; source "$1"; GOTMPDIR="$2" make_toolchain_dirs`,
		"agent-run-lib-test", libPath, target,
	).CombinedOutput()
	if err != nil {
		t.Fatalf("make_toolchain_dirs failed: %v\noutput: %s", err, out)
	}
	if fi, statErr := os.Stat(target); statErr != nil || !fi.IsDir() {
		t.Fatalf("GOTMPDIR %q was not created by make_toolchain_dirs (stat err: %v)", target, statErr)
	}
}

// TestAgentRunLib_MakeToolchainDirsNoopWhenUnset asserts the guard's other
// half: an env without GOTMPDIR set (a run whose scans found no Go) does
// nothing — no error, no directory conjured from nothing.
func TestAgentRunLib_MakeToolchainDirsNoopWhenUnset(t *testing.T) {
	libPath, err := filepath.Abs(agentRunLibPath)
	if err != nil {
		t.Fatalf("resolve agent-run-lib.sh path: %v", err)
	}
	out, err := exec.Command("bash", "-c",
		`set -euo pipefail; unset GOTMPDIR; source "$1"; make_toolchain_dirs; echo ok`,
		"agent-run-lib-test", libPath,
	).CombinedOutput()
	if err != nil {
		t.Fatalf("make_toolchain_dirs (unset GOTMPDIR) failed: %v\noutput: %s", err, out)
	}
	if got := string(out); got != "ok\n" {
		t.Errorf("output = %q, want just \"ok\\n\" (no side effects when GOTMPDIR is unset)", got)
	}
}

// TestAgentRunLib_MaybeExecTaskModePreservesPATH: maybe_exec_task_mode must
// not `exec /bin/sh -lc "$1"` — the `-l` makes it a login shell, which sources
// /etc/profile and reassembles PATH from scratch, destroying every
// BYOI/devcontainer image's own Dockerfile ENV PATH toolchain before the task
// command ever runs. Plain `-c` (no login) must leave an inherited PATH
// byte-for-byte untouched.
func TestAgentRunLib_MaybeExecTaskModePreservesPATH(t *testing.T) {
	libPath, err := filepath.Abs(agentRunLibPath)
	if err != nil {
		t.Fatalf("resolve agent-run-lib.sh path: %v", err)
	}
	const wantPATH = "/wardyn-test-marker/bin:/wardyn-test-marker/sbin"

	cmd := exec.Command("bash", "-c",
		`set -euo pipefail; source "$1"; export PATH="$2" WARDYN_TASK_MODE=exec; maybe_exec_task_mode 'printf "%s" "$PATH"'`,
		"agent-run-lib-test", libPath, wantPATH,
	)
	out, err := cmd.Output() // stdout only; maybe_exec_task_mode's own banner goes to stderr
	if err != nil {
		t.Fatalf("maybe_exec_task_mode failed: %v", err)
	}
	if got := string(out); got != wantPATH {
		t.Errorf("PATH inside exec task mode = %q, want unchanged %q (a login shell (-l) is reassembling it via /etc/profile)", got, wantPATH)
	}
}

// TestAgentRunLib_SelftestReportRepoAndGitFailsClosedWithoutHelper:
// selftest_report_repo_and_git must not be report-only — a BYOI-wrapped image
// that COPYs the wardyn-git-helper binary onto PATH without wiring `git
// config --system credential.helper` (only the prebuilt claude-code/codex-cli
// images bake that RUN line in) would pass --selftest cleanly even though a
// granted run's git brokering would silently never fire. It fails closed
// (nonzero return) exactly when a git grant is present and no helper is
// wired.
func TestAgentRunLib_SelftestReportRepoAndGitFailsClosedWithoutHelper(t *testing.T) {
	libPath, err := filepath.Abs(agentRunLibPath)
	if err != nil {
		t.Fatalf("resolve agent-run-lib.sh path: %v", err)
	}
	home := t.TempDir()

	run := func(t *testing.T, extraEnv []string) (out string, rc int) {
		t.Helper()
		cmd := exec.Command("bash", "-c",
			`set -uo pipefail; source "$1"; selftest_report_repo_and_git; echo "RC=$?"`,
			"agent-run-lib-test", libPath,
		)
		cmd.Env = append(os.Environ(), "HOME="+home)
		cmd.Env = append(cmd.Env, extraEnv...)
		b, cmdErr := cmd.CombinedOutput()
		if cmdErr != nil {
			t.Fatalf("selftest_report_repo_and_git harness failed: %v\noutput: %s", cmdErr, b)
		}
		out = string(b)
		if _, scanErr := fmt.Sscanf(out[strings.LastIndex(out, "RC=")+len("RC="):], "%d", &rc); scanErr != nil {
			t.Fatalf("could not parse RC= from output: %q", out)
		}
		return out, rc
	}

	t.Run("no grant, no helper wired -> report-only, rc=0", func(t *testing.T) {
		_, rc := run(t, []string{"GIT_CONFIG_NOSYSTEM=1", "WARDYN_GITHUB_GRANT_ID=", "WARDYN_GIT_PAT_GRANTS="})
		if rc != 0 {
			t.Errorf("rc = %d, want 0 (no grant means an unwired helper is not a failure)", rc)
		}
	})

	t.Run("grant present, no helper wired -> fails closed, rc=1", func(t *testing.T) {
		out, rc := run(t, []string{"GIT_CONFIG_NOSYSTEM=1", "WARDYN_GITHUB_GRANT_ID=gh-grant-1", "WARDYN_GIT_PAT_GRANTS="})
		if rc != 1 {
			t.Errorf("rc = %d, want 1 (grant present + no credential helper must fail closed)\noutput: %s", rc, out)
		}
	})

	t.Run("grant present, helper wired -> rc=0", func(t *testing.T) {
		sysConfig := filepath.Join(t.TempDir(), "gitconfig")
		if err := os.WriteFile(sysConfig, []byte("[credential]\n\thelper = /bin/true\n"), 0o644); err != nil {
			t.Fatalf("write fake system gitconfig: %v", err)
		}
		out, rc := run(t, []string{"GIT_CONFIG_SYSTEM=" + sysConfig, "WARDYN_GITHUB_GRANT_ID=gh-grant-1", "WARDYN_GIT_PAT_GRANTS="})
		if rc != 0 {
			t.Errorf("rc = %d, want 0 (helper wired must pass)\noutput: %s", rc, out)
		}
	})
}

// cloneOne runs agent-run-lib.sh's clone_one under the lib's set -euo pipefail and reports
// whether the shell got past it: a clone failure is a governance signal, never fatal.
func cloneOne(t *testing.T, url, dest, ref string) string {
	t.Helper()
	libPath, err := filepath.Abs(agentRunLibPath)
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("bash", "-c", `set -euo pipefail; source "$1"; clone_one "$2" "$3" "" "$4"; echo CONTINUED`,
		"agent-run-lib-test", libPath, url, dest, ref)
	cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0", "WARDYN_RUN_ID=") // no run id: name_run_branch leaves git config alone
	out, err := cmd.CombinedOutput()
	if err != nil || !strings.Contains(string(out), "CONTINUED") {
		t.Fatalf("clone_one did not continue: %v\n%s", err, out)
	}
	return string(out)
}

// A clone target that already holds a folder of the person's own files (a writable local_dir mount
// over the repo's default target) is never deleted or cloned over, whether or not a ref is pinned.
func TestAgentRunLib_CloneNeverDeletesAPreexistingTarget(t *testing.T) {
	for _, ref := range []string{"", "main"} {
		dest := filepath.Join(t.TempDir(), "widget")
		if err := os.MkdirAll(dest, 0o755); err != nil {
			t.Fatal(err)
		}
		mine := filepath.Join(dest, "notes.txt")
		if err := os.WriteFile(mine, []byte("mine"), 0o600); err != nil {
			t.Fatal(err)
		}
		out := cloneOne(t, "file:///nonexistent-repo", dest, ref)
		if b, err := os.ReadFile(mine); err != nil || string(b) != "mine" {
			t.Errorf("ref %q: the person's file was lost (%v):\n%s", ref, err, out)
		}
		if !strings.Contains(out, "clone SKIPPED for "+dest) {
			t.Errorf("ref %q: no skip line:\n%s", ref, out)
		}
	}
}

// A target that cannot be created (under a read-only mount) skips the clone instead of killing the run.
func TestAgentRunLib_CloneIntoAnUncreatableTargetContinues(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores the read-only directory mode this test relies on")
	}
	ro := t.TempDir()
	if err := os.Chmod(ro, 0o555); err != nil { //nolint:gosec // test fixture: a read-only parent
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(ro, 0o755) }) //nolint:gosec // restore so TempDir cleanup can remove it
	out := cloneOne(t, "file:///nonexistent-repo", filepath.Join(ro, "widget"), "main")
	if !strings.Contains(out, "cannot be created") {
		t.Errorf("no skip line for the uncreatable target:\n%s", out)
	}
}

// A sha ref still reaches the fetch fallback after the direct --branch attempt fails, and checks the
// commit out into a target that did not exist.
func TestAgentRunLib_CloneByShaUsesTheFetchFallback(t *testing.T) {
	src := t.TempDir()
	git := func(args ...string) string {
		t.Helper()
		out, err := exec.Command("git", append([]string{"-C", src, "-c", "user.name=t", "-c", "user.email=t@example.test"}, args...)...).CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	git("init", "-q")
	git("config", "uploadpack.allowAnySHA1InWant", "true")
	if err := os.WriteFile(filepath.Join(src, "README"), []byte("hi"), 0o600); err != nil {
		t.Fatal(err)
	}
	git("add", "README")
	git("commit", "-q", "-m", "one")
	sha := git("rev-parse", "HEAD")
	dest := filepath.Join(t.TempDir(), "widget")
	out := cloneOne(t, "file://"+src, dest, sha)
	if !strings.Contains(out, "via fetch") {
		t.Errorf("the sha clone did not take the fetch fallback:\n%s", out)
	}
	if b, err := os.ReadFile(filepath.Join(dest, "README")); err != nil || string(b) != "hi" {
		t.Errorf("the commit was not checked out (%v):\n%s", err, out)
	}
}

// A pinned ref whose fetch fails leaves the target as the attempt found it, not holding a bare .git
// that the next start would take for a populated checkout and never retry; the retry then clones.
func TestAgentRunLib_FailedFetchLeavesTheTargetRetryable(t *testing.T) {
	src := t.TempDir()
	git := func(args ...string) string {
		t.Helper()
		out, err := exec.Command("git", append([]string{"-C", src, "-c", "user.name=t", "-c", "user.email=t@example.test"}, args...)...).CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	git("init", "-q")
	git("config", "uploadpack.allowAnySHA1InWant", "true")
	if err := os.WriteFile(filepath.Join(src, "README"), []byte("hi"), 0o600); err != nil {
		t.Fatal(err)
	}
	git("add", "README")
	git("commit", "-q", "-m", "one")
	dest := filepath.Join(t.TempDir(), "widget")
	out := cloneOne(t, "file://"+src, dest, strings.Repeat("0", 40))
	if !strings.Contains(out, "clone FAILED for "+dest) {
		t.Fatalf("no failure line for a sha the remote does not have:\n%s", out)
	}
	if left, _ := os.ReadDir(dest); len(left) != 0 {
		t.Fatalf("the failed fetch left %d entr(ies) in the target (a bare .git reads as a checkout):\n%s", len(left), out)
	}
	out = cloneOne(t, "file://"+src, dest, git("rev-parse", "HEAD"))
	if b, err := os.ReadFile(filepath.Join(dest, "README")); err != nil || string(b) != "hi" {
		t.Errorf("the retry did not clone into the target (%v):\n%s", err, out)
	}
}

// harnessEnv is a fake agent home for the harness-state functions: HOME, the work drive and a PATH whose stub
// claude and codex record their working directory and argv to STUB_LOG.
type harnessEnv struct {
	t          *testing.T
	home, log  string
	bin, lib   string
	extraEnv   []string
	scriptsDir string
	run        string // WARDYN_RUN_ID
}

const harnessRunID = "11111111-2222-4333-8444-555555555555"

// rel is this run's harness directory, relative to HOME.
func (e *harnessEnv) rel() string { return "work/.wardyn/harness/run-" + e.run + "/" }

func newHarnessEnv(t *testing.T) *harnessEnv {
	t.Helper()
	lib, err := filepath.Abs(agentRunLibPath)
	if err != nil {
		t.Fatal(err)
	}
	e := &harnessEnv{t: t, home: t.TempDir(), lib: lib, bin: t.TempDir(), scriptsDir: t.TempDir(), run: harnessRunID}
	e.log = filepath.Join(e.bin, "stub.log")
	for _, name := range []string{"claude", "codex"} {
		stub := "#!/bin/sh\nprintf '%s|%s %s\\n' \"$PWD\" \"$(basename \"$0\")\" \"$*\" >> \"$STUB_LOG\"\n"
		if err := os.WriteFile(filepath.Join(e.bin, name), []byte(stub), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.MkdirAll(filepath.Join(e.home, "work"), 0o755); err != nil {
		t.Fatal(err)
	}
	return e
}

func (e *harnessEnv) env() []string {
	return append([]string{"HOME=" + e.home, "PATH=" + e.bin + ":/usr/bin:/bin", "STUB_LOG=" + e.log, "WARDYN_RUN_ID=" + e.run}, e.extraEnv...)
}

// lib runs script with agent-run-lib.sh sourced.
func (e *harnessEnv) libRun(script string) (string, error) {
	e.t.Helper()
	cmd := exec.Command("bash", "-c", `source "$1"; `+script, "harness-test", e.lib)
	cmd.Env = e.env()
	out, err := cmd.CombinedOutput()
	return string(out), err
}

// launcher writes an image's agent-run with its library sourced from the tree and returns its path.
func (e *harnessEnv) launcher(image string) string {
	e.t.Helper()
	src, err := os.ReadFile(filepath.Join("../../../deploy/images", image, "agent-run"))
	if err != nil {
		e.t.Fatal(err)
	}
	body := strings.Replace(string(src), "source /usr/local/bin/agent-run-lib.sh", `source "`+e.lib+`"`, 1)
	path := filepath.Join(e.scriptsDir, image+"-agent-run")
	if err := os.WriteFile(path, []byte(body), 0o755); err != nil {
		e.t.Fatal(err)
	}
	return path
}

// agentRun runs an image's agent-run with its library sourced from the tree.
func (e *harnessEnv) agentRun(image string, args ...string) (string, error) {
	e.t.Helper()
	path := e.launcher(image)
	cmd := exec.Command("bash", append([]string{path}, args...)...)
	cmd.Env, cmd.Stdin = e.env(), strings.NewReader("")
	out, err := cmd.CombinedOutput()
	return string(out), err
}

func (e *harnessEnv) write(rel, body string, mode os.FileMode) {
	e.t.Helper()
	p := filepath.Join(e.home, rel)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		e.t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(body), mode); err != nil {
		e.t.Fatal(err)
	}
}

func (e *harnessEnv) stubCalls() string {
	b, _ := os.ReadFile(e.log)
	return string(b)
}

const harnessConvID = "0b6c1a2e-3f4d-4e5f-8a9b-0c1d2e3f4a5b"

// TestLinkHarnessState_RefusesPlantedPath: a symlink or a file where the harness directory belongs is refused with
// one line, and the config directory's transcripts are not moved through it.
func TestLinkHarnessState_RefusesPlantedPath(t *testing.T) {
	for _, plant := range []string{"symlink", "file"} {
		e := newHarnessEnv(t)
		e.write(".claude/projects/p/"+harnessConvID+".jsonl", "{}\n", 0o600)
		planted := filepath.Join(e.home, e.rel()+"claude")
		if err := os.MkdirAll(filepath.Dir(planted), 0o755); err != nil {
			t.Fatal(err)
		}
		if plant == "symlink" {
			if err := os.Symlink(t.TempDir(), planted); err != nil {
				t.Fatal(err)
			}
		} else if err := os.WriteFile(planted, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		out, err := e.libRun(`link_harness_state claude-code`)
		if err == nil || !strings.Contains(out, "not a plain directory") || strings.Count(strings.TrimSpace(out), "\n") != 0 {
			t.Fatalf("%s: link_harness_state = %v %q; want a one-line refusal", plant, err, out)
		}
		if fi, err := os.Lstat(filepath.Join(e.home, ".claude/projects")); err != nil || fi.Mode()&os.ModeSymlink != 0 {
			t.Fatalf("%s: the config directory's projects/ was replaced (%v)", plant, err)
		}
	}
}

// TestLinkHarnessState_AfterPrep: the link runs after the config preparation, on boot and again on revive, and
// the transcripts survive both: projects/ is a symlink into the work drive and holds the conversation.
func TestLinkHarnessState_AfterPrep(t *testing.T) {
	e := newHarnessEnv(t)
	e.extraEnv = []string{"CLAUDE_CONFIG_DIR=" + filepath.Join(e.home, ".claude-run")}
	e.write(".claude-run/projects/p/"+harnessConvID+".jsonl", "{}\n", 0o600)
	// A real ~/.claude/projects, which prep's cp -a copies onto the run's config dir on every pass, link and all.
	e.write(".claude/projects/q/home-transcript.jsonl", "{}\n", 0o600)
	for i := 0; i < 2; i++ {
		if out, err := e.libRun(`prepare_claude_config_dir; materialize_managed_claude_config; link_harness_state claude-code`); err != nil {
			t.Fatalf("prep then link (pass %d): %v %s", i, err, out)
		}
	}
	link := filepath.Join(e.home, ".claude-run/projects")
	dst, err := os.Readlink(link)
	if err != nil || dst != filepath.Join(e.home, e.rel()+"claude/projects") {
		t.Fatalf("projects/ link = %q, %v; want the work drive's harness directory", dst, err)
	}
	if _, err := os.Stat(filepath.Join(link, "p", harnessConvID+".jsonl")); err != nil {
		t.Fatalf("the transcript did not survive the prep and the link: %v", err)
	}
	if _, err := os.Stat(filepath.Join(link, "q", "home-transcript.jsonl")); err != nil {
		t.Fatalf("the home directory's transcript did not reach the work drive: %v", err)
	}
	if fi, err := os.Lstat(link); err != nil || fi.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("projects/ after the second prep = %v, %v; want still the link", fi, err)
	}
}

// TestAgentRunAtPause_ErasesOnlyManagedLogin: --at-pause records the conversation (session.json, 0600) and prints
// only that line; it erases the config directory's credential file only on a managed subscription.
func TestAgentRunAtPause_ErasesOnlyManagedLogin(t *testing.T) {
	for _, managed := range []bool{true, false} {
		e := newHarnessEnv(t)
		e.write(e.rel()+"claude/projects/p/"+harnessConvID+".jsonl", "{}\n", 0o600)
		e.write(".claude/.credentials.json", `{"secret":"in-sandbox-login-value"}`, 0o600)
		if managed {
			e.extraEnv = []string{"WARDYN_CLAUDE_MANAGED_B64=e30="}
		}
		out, err := e.agentRun("claude-code", "--at-pause")
		if err != nil || !strings.Contains(out, `"conversation_id":"`+harnessConvID+`"`) || strings.Contains(out, "in-sandbox-login-value") {
			t.Fatalf("managed=%v: --at-pause = %v %q; want the session line and no value", managed, err, out)
		}
		fi, err := os.Stat(filepath.Join(e.home, e.rel()+"session.json"))
		if err != nil || fi.Mode().Perm() != 0o600 {
			t.Fatalf("managed=%v: session.json %v %v; want mode 0600", managed, fi, err)
		}
		_, err = os.Stat(filepath.Join(e.home, ".claude/.credentials.json"))
		if managed != os.IsNotExist(err) {
			t.Fatalf("managed=%v: credential file stat %v; want erased only when managed", managed, err)
		}
	}
}

// TestAgentRunAtPause_NoTranscript: with no transcript the record names the harness and no conversation.
func TestAgentRunAtPause_NoTranscript(t *testing.T) {
	e := newHarnessEnv(t)
	out, err := e.agentRun("codex-cli", "--at-pause")
	if err != nil || !strings.Contains(out, `{"harness":"codex-cli","run_id":"`+e.run+`","conversation_id":""}`) {
		t.Fatalf("--at-pause = %v %q; want an empty conversation id", err, out)
	}
}

// TestRevive_ResumesById_Claude: the revive session resumes the recorded conversation by id from its project
// directory when ~/.wardyn/workdir is missing, and continues the most recent one in ~/work otherwise.
func TestRevive_ResumesById_Claude(t *testing.T) {
	e := newHarnessEnv(t)
	proj := filepath.Join(e.home, "work", "repo")
	if err := os.MkdirAll(proj, 0o755); err != nil {
		t.Fatal(err)
	}
	e.write(".wardyn/prep-done", "", 0o600)
	e.write(e.rel()+"session.json",
		`{"harness":"claude-code","run_id":"`+e.run+`","conversation_id":"`+harnessConvID+`","project_path":"`+proj+`"}`+"\n", 0o600)
	if out, err := e.agentRun("claude-code", "--continue"); err != nil {
		t.Fatalf("--continue: %v %s", err, out)
	}
	if got := e.stubCalls(); !strings.Contains(got, proj+"|claude --resume "+harnessConvID) {
		t.Fatalf("claude calls %q; want --resume %s in %s", got, harnessConvID, proj)
	}

	f := newHarnessEnv(t)
	f.write(".wardyn/prep-done", "", 0o600)
	if out, err := f.agentRun("claude-code", "--continue"); err != nil {
		t.Fatalf("--continue without a record: %v %s", err, out)
	}
	if got := f.stubCalls(); !strings.Contains(got, filepath.Join(f.home, "work")+"|claude --continue") {
		t.Fatalf("claude calls %q; want --continue in ~/work", got)
	}
}

// TestRevive_ResumesById_Codex: codex's revive pane resumes the recorded conversation by id; another harness's
// record is not read as codex's.
func TestRevive_ResumesById_Codex(t *testing.T) {
	e := newHarnessEnv(t)
	e.write(".wardyn/prep-done", "", 0o600)
	e.write(e.rel()+"session.json",
		`{"harness":"codex-cli","run_id":"`+e.run+`","conversation_id":"`+harnessConvID+`","project_path":"`+filepath.Join(e.home, "work")+`"}`+"\n", 0o600)
	if out, err := e.agentRun("codex-cli", "--continue"); err != nil {
		t.Fatalf("--continue: %v %s", err, out)
	}
	if got := e.stubCalls(); !strings.Contains(got, "|codex resume "+harnessConvID) {
		t.Fatalf("codex calls %q; want resume %s", got, harnessConvID)
	}
	if out, err := e.libRun(`harness_session_id claude-code`); err != nil || strings.TrimSpace(out) != "" {
		t.Fatalf("claude-code id from a codex record = %q, %v; want none", out, err)
	}
}

// TestAgentRunAtPause_RecordWriteFails: when session.json cannot be written (its directory is read-only) while the
// transcript is still readable, --at-pause prints no record and exits 4, which the pause reads as not resumable.
func TestAgentRunAtPause_RecordWriteFails(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("a read-only directory does not stop root")
	}
	e := newHarnessEnv(t)
	e.write(e.rel()+"claude/projects/p/"+harnessConvID+".jsonl", "{}\n", 0o600)
	hd := filepath.Join(e.home, e.rel())
	if err := os.Chmod(hd, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(hd, 0o755) })
	out, err := e.agentRun("claude-code", "--at-pause")
	var ee *exec.ExitError
	if !errors.As(err, &ee) || ee.ExitCode() != 4 || strings.Contains(out, `"conversation_id":"`+harnessConvID+`"`) {
		t.Fatalf("--at-pause with an unwritable record = %v %q; want exit 4 and no record", err, out)
	}
	if _, err := os.Stat(filepath.Join(hd, "session.json")); !os.IsNotExist(err) {
		t.Fatalf("session.json stat %v; want none written", err)
	}
}

// TestRevive_ResumesById_ReusedDrive: a work drive reused by a later run keeps the earlier run's transcript and
// record, and the later run resumes nothing of it; each of two runs on one drive records and resumes only its own.
func TestRevive_ResumesById_ReusedDrive(t *testing.T) {
	e := newHarnessEnv(t)
	e.write(".wardyn/prep-done", "", 0o600)
	e.write(e.rel()+"claude/projects/p/"+harnessConvID+".jsonl", "{}\n", 0o600)
	if out, err := e.agentRun("claude-code", "--at-pause"); err != nil || !strings.Contains(out, harnessConvID) {
		t.Fatalf("first run's --at-pause = %v %q", err, out)
	}

	// The next run on the same drive, with no conversation of its own yet.
	e.run = "99999999-2222-4333-8444-555555555555"
	if out, err := e.agentRun("claude-code", "--at-pause"); err != nil || strings.Contains(out, harnessConvID) {
		t.Fatalf("second run's --at-pause = %v %q; want no conversation of the first run", err, out)
	}
	if out, err := e.libRun(`harness_session_id claude-code`); err != nil || strings.TrimSpace(out) != "" {
		t.Fatalf("second run's resume id = %q, %v; want none", out, err)
	}
	if out, err := e.agentRun("claude-code", "--continue"); err != nil {
		t.Fatalf("--continue: %v %s", err, out)
	}
	if got := e.stubCalls(); strings.Contains(got, "--resume") {
		t.Fatalf("claude calls %q; the second run resumed the first run's conversation", got)
	}

	// The second run's own conversation is the one it resumes; the first run still resumes its own.
	const second = "1a2b3c4d-5e6f-4a7b-8c9d-0e1f2a3b4c5d"
	e.write(e.rel()+"claude/projects/p/"+second+".jsonl", "{}\n", 0o600)
	if out, err := e.agentRun("claude-code", "--at-pause"); err != nil || !strings.Contains(out, second) {
		t.Fatalf("second run's --at-pause with its own transcript = %v %q", err, out)
	}
	for run, want := range map[string]string{"99999999-2222-4333-8444-555555555555": second, harnessRunID: harnessConvID} {
		e.run = run
		if out, _ := e.libRun(`harness_session_id claude-code`); strings.TrimSpace(out) != want {
			t.Fatalf("run %s resume id = %q; want %s", run, out, want)
		}
	}
}

// TestAgentRunAtPause_RecordIsADirectory: a directory (or a symlink) at session.json is refused before the rename,
// with the transcript still readable: no record is printed and --at-pause exits 4, which the pause reads as not
// resumable.
func TestAgentRunAtPause_RecordIsADirectory(t *testing.T) {
	for _, plant := range []string{"directory", "symlink"} {
		e := newHarnessEnv(t)
		e.write(e.rel()+"claude/projects/p/"+harnessConvID+".jsonl", "{}\n", 0o600)
		rec := filepath.Join(e.home, e.rel(), "session.json")
		var err error
		if plant == "directory" {
			err = os.Mkdir(rec, 0o755)
		} else {
			err = os.Symlink(filepath.Join(t.TempDir(), "elsewhere.json"), rec)
		}
		if err != nil {
			t.Fatal(err)
		}
		out, err := e.agentRun("claude-code", "--at-pause")
		var ee *exec.ExitError
		if !errors.As(err, &ee) || ee.ExitCode() != 4 || strings.Contains(out, `"conversation_id":"`+harnessConvID+`"`) {
			t.Fatalf("%s at session.json: --at-pause = %v %q; want exit 4 and no record", plant, err, out)
		}
		if plant == "directory" {
			if entries, _ := os.ReadDir(rec); len(entries) != 0 {
				t.Fatalf("the record landed inside the directory: %v", entries)
			}
		}
	}
}

// carriedHarnessSet is what a move carries of the work folder, with the pause seam's harness filter
// (internal/api carriedSet): every login-named file beneath the harness directory and every symlink directly in it
// left out.
func carriedHarnessSet() movepack.Set {
	const h = "/home/agent/work/.wardyn/harness"
	return movepack.Set{Roots: []string{"/home/agent/work"}, Exclude: []string{
		movepack.SubtreeName(h, ".credentials.json"), movepack.SubtreeName(h, "auth.json"), movepack.LinksIn(h),
	}}
}

// TestMove_CarriedStateHarnessResumes: the harness's transcripts reach the work folder through the link and
// --at-pause records the conversation; the carried set, packed and unpacked with the move's own filter into a fresh
// destination, leaves the harness login files and a symlink in the harness directory out, and the destination's
// --revive resumes the conversation by id in its project directory: Claude Code with --resume <id>, Codex with
// resume <id>. Every file is synthetic.
func TestMove_CarriedStateHarnessResumes(t *testing.T) {
	for _, c := range []struct{ image, transcript, want string }{
		{"claude-code", ".claude/projects/p/" + harnessConvID + ".jsonl", "|claude --resume " + harnessConvID},
		{"codex-cli", ".codex/sessions/2026/11/27/rollout-2026-11-27T10-00-00-" + harnessConvID + ".jsonl", "|codex resume " + harnessConvID},
	} {
		t.Run(c.image, func(t *testing.T) {
			base := t.TempDir()
			e := newHarnessEnv(t)
			e.home = filepath.Join(base, "home", "agent")
			proj := filepath.Join(e.home, "work", "repo")
			if err := os.MkdirAll(proj, 0o755); err != nil {
				t.Fatal(err)
			}
			e.write(".wardyn/workdir", proj, 0o600)
			if out, err := e.libRun(`link_harness_state ` + c.image); err != nil {
				t.Fatalf("link_harness_state: %v %s", err, out)
			}
			e.write(c.transcript, "{}\n", 0o600)
			if out, err := e.agentRun(c.image, "--at-pause"); err != nil || !strings.Contains(out, `"conversation_id":"`+harnessConvID+`"`) {
				t.Fatalf("--at-pause: %v %q", err, out)
			}
			harness := filepath.Join("work", ".wardyn", "harness")
			deep := filepath.Join(append([]string{harness}, strings.Split(strings.Repeat("d/", 12), "/")...)...)
			left := []string{filepath.Join(harness, ".credentials.json"), filepath.Join(e.rel(), "claude", "auth.json"), filepath.Join(deep, "auth.json")}
			for _, f := range left {
				e.write(f, "synthetic\n", 0o600)
			}
			e.write("work/repo/auth.json", "synthetic project file\n", 0o644)
			if err := os.Symlink(filepath.Join(e.home, ".claude"), filepath.Join(e.home, harness, "run-planted")); err != nil {
				t.Fatal(err)
			}

			set := carriedHarnessSet()
			var stream bytes.Buffer
			if _, err := movefs.Export(&stream, set, base); err != nil {
				t.Fatalf("export: %v", err)
			}
			if err := os.RemoveAll(e.home); err != nil {
				t.Fatal(err)
			}
			if err := os.MkdirAll(filepath.Join(e.home, "work"), 0o755); err != nil {
				t.Fatal(err)
			}
			if _, err := movefs.Extract(&stream, movefs.ExtractOptions{Set: set, MaxBytes: 1 << 30, Mounts: []string{"/home/agent/work"}, Base: base}); err != nil {
				t.Fatalf("import: %v", err)
			}
			for _, f := range append(left, filepath.Join(harness, "run-planted")) {
				if _, err := os.Lstat(filepath.Join(e.home, f)); !errors.Is(err, os.ErrNotExist) {
					t.Errorf("%s reached the destination: %v", f, err)
				}
			}
			if _, err := os.Stat(filepath.Join(e.home, "work/repo/auth.json")); err != nil {
				t.Errorf("the project's own auth.json did not reach the destination: %v", err)
			}
			if _, err := os.Stat(filepath.Join(e.home, e.rel(), "session.json")); err != nil {
				t.Fatalf("session.json did not reach the destination: %v", err)
			}

			e.reviveUntil(t, c.image, proj+c.want)
		})
	}
}

// reviveUntil runs image's agent-run --revive with the human landed in the agent until the stub log holds want.
func (e *harnessEnv) reviveUntil(t *testing.T, image, want string) {
	t.Helper()
	e.revive(t, image, []string{"WARDYN_INTERACTIVE_START=agent"}, func() bool { return strings.Contains(e.stubCalls(), want) })
}

// revive runs image's agent-run --revive with env added, a tmux stand-in that starts the session's command in the
// background and agent-run on PATH, until done holds; then it stops the revive's process group.
func (e *harnessEnv) revive(t *testing.T, image string, env []string, done func() bool) {
	t.Helper()
	script := e.launcher(image)
	for name, body := range map[string]string{
		"agent-run": "#!/bin/sh\nexec bash " + script + " \"$@\"\n",
		"tmux":      "#!/bin/sh\n[ \"$1\" = new-session ] || exit 1\nfor a; do cmd=\"$a\"; done\nnohup sh -c \"$cmd\" </dev/null >/dev/null 2>&1 &\nexit 0\n",
	} {
		if err := os.WriteFile(filepath.Join(e.bin, name), []byte(body), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	cmd := exec.Command("bash", script, "--revive")
	cmd.Env, cmd.Stdin = append(e.env(), env...), strings.NewReader("")
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		_ = cmd.Wait()
	}()
	for deadline := time.Now().Add(30 * time.Second); time.Now().Before(deadline); time.Sleep(100 * time.Millisecond) {
		if done() {
			return
		}
	}
	t.Fatalf("--revive: never done; calls %q; revive said %s", e.stubCalls(), out.String())
}

// TestRevive_CodexStartGate: codex's revive starts the recorded conversation only when the run landed the human
// in the agent (WARDYN_INTERACTIVE_START=agent), writing agent-started; otherwise it writes no marker and starts
// nothing, and the first attach starts a fresh codex.
func TestRevive_CodexStartGate(t *testing.T) {
	for _, landed := range []bool{true, false} {
		e := newHarnessEnv(t)
		e.write(e.rel()+"session.json", `{"harness":"codex-cli","run_id":"`+e.run+`","conversation_id":"`+harnessConvID+`","project_path":"`+filepath.Join(e.home, "work")+`"}`+"\n", 0o600)
		marker := filepath.Join(e.home, ".wardyn", "agent-started")
		prepped := func() bool { _, err := os.Stat(filepath.Join(e.home, ".wardyn", "prep-done")); return err == nil }
		if landed {
			e.revive(t, "codex-cli", []string{"WARDYN_INTERACTIVE_START=agent"}, func() bool { return strings.Contains(e.stubCalls(), "|codex resume "+harnessConvID) })
			if _, err := os.Stat(marker); err != nil {
				t.Fatalf("no agent-started marker after a landed revive: %v", err)
			}
			continue
		}
		e.revive(t, "codex-cli", nil, prepped)
		time.Sleep(500 * time.Millisecond)
		if _, err := os.Stat(marker); !errors.Is(err, os.ErrNotExist) || e.stubCalls() != "" {
			t.Fatalf("a revive with the human not landed: marker %v, calls %q; want neither", err, e.stubCalls())
		}
	}
}

// TestAgentRunAtPause_RefusesAnOptionLikeId: a transcript whose name is not a conversation id, one that starts
// with "-" included, is never recorded as one, so no id reaches the CLI as an option.
func TestAgentRunAtPause_RefusesAnOptionLikeId(t *testing.T) {
	for _, name := range []string{"-cccccccc", "-cccccccc-cccc-cccc-cccc-cccccccccccc", "cccccccc", "0b6c1a2e-3f4d-4e5f-8a9b-0c1d2e3f4a5b-x"} {
		e := newHarnessEnv(t)
		e.write(e.rel()+"claude/projects/p/"+name+".jsonl", "{}\n", 0o600)
		out, err := e.agentRun("claude-code", "--at-pause")
		if err != nil || !strings.Contains(out, `"conversation_id":""`) {
			t.Fatalf("--at-pause over %q = %v %q; want a record with no id", name, err, out)
		}
		e.write(e.rel()+"session.json", `{"harness":"claude-code","run_id":"`+e.run+`","conversation_id":"`+name+`"}`+"\n", 0o600)
		if out, err := e.libRun(`harness_session_id claude-code`); err != nil || strings.TrimSpace(out) != "" {
			t.Fatalf("harness_session_id over a recorded %q = %q, %v; want none", name, out, err)
		}
	}
}

// TestRevive_ResumesById_RefusesSymlinkedProjectPath: a project_path reached through a symlink under ~/work is
// not used, whatever the link points at.
func TestRevive_ResumesById_RefusesSymlinkedProjectPath(t *testing.T) {
	e := newHarnessEnv(t)
	real := filepath.Join(e.home, "work", "real", "repo")
	if err := os.MkdirAll(real, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(e.home, "work", "real"), filepath.Join(e.home, "work", "link")); err != nil {
		t.Fatal(err)
	}
	for _, pp := range []string{filepath.Join(e.home, "work", "link", "repo"), filepath.Join(e.home, "work", "link")} {
		e.write(e.rel()+"session.json", `{"harness":"claude-code","run_id":"`+e.run+`","conversation_id":"`+harnessConvID+`","project_path":"`+pp+`"}`+"\n", 0o600)
		if out, err := e.libRun(`harness_session_path`); err != nil || strings.TrimSpace(out) != "" {
			t.Fatalf("harness_session_path over %s = %q, %v; want none", pp, out, err)
		}
	}
	e.write(e.rel()+"session.json", `{"harness":"claude-code","run_id":"`+e.run+`","conversation_id":"`+harnessConvID+`","project_path":"`+real+`"}`+"\n", 0o600)
	if out, err := e.libRun(`harness_session_path`); err != nil || strings.TrimSpace(out) != real {
		t.Fatalf("harness_session_path over a plain directory = %q, %v; want %s", out, err, real)
	}
}
