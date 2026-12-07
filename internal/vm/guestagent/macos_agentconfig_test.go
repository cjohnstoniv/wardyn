// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

//go:build unix

package guestagent

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/cjohnstoniv/wardyn/internal/agentconfig"
)

// A drive the run names in WARDYN_AGENT_CONFIG_DIRS gives its skill before the task starts, under the
// image's same-named one, and a run that names none is left as it was.
func TestAgentRunAgentConfig(t *testing.T) {
	r := newLaunchRig(t, map[string]string{"WARDYN_TASK_MODE": "exec"})
	drive := filepath.Join(r.home, "drive")
	r.a.Env["WARDYN_AGENT_CONFIG_DIRS"] = drive
	for path, body := range map[string]string{
		drive + "/.claude/skills/hello/SKILL.md": "drive hello",
		drive + "/.claude/skills/img/SKILL.md":   "drive img",
		r.home + "/.claude/skills/img/SKILL.md":  "image img",
	} {
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if code := r.a.Main([]string{"make test"}); code != 0 {
		t.Fatalf("exit %d: %s", code, r.stderr.String())
	}
	for path, want := range map[string]string{
		"/.claude/skills/hello/SKILL.md": "drive hello",
		"/.claude/skills/img/SKILL.md":   "image img",
	} {
		if b, err := os.ReadFile(r.home + path); err != nil || string(b) != want {
			t.Errorf("%s = %q, %v; want %q", path, b, err, want)
		}
	}
	if !strings.Contains(r.stderr.String(), `took ".claude/skills/hello"`) {
		t.Errorf("stderr does not say what was taken:\n%s", r.stderr.String())
	}
	if _, err := os.Stat(r.home + "/.wardyn/agent-config.json"); err != nil {
		t.Errorf("no state file: %v", err)
	}

	bare := newLaunchRig(t, map[string]string{"WARDYN_TASK_MODE": "exec"})
	if code := bare.a.Main([]string{"make test"}); code != 0 {
		t.Fatalf("exit %d: %s", code, bare.stderr.String())
	}
	if _, err := os.Stat(bare.home + "/.wardyn/agent-config.json"); !os.IsNotExist(err) {
		t.Errorf("a run that names no drive wrote a state file: %v", err)
	}
}

// --prepare for a shell run with both harnesses prepares each in turn, and takes the drives' agent config once,
// after both: the start's one state file says what it installed, never what a second pass found already there.
func TestAgentRunPrepareTwoHarnessesLayersOnce(t *testing.T) {
	r := newLaunchRig(t, map[string]string{"WARDYN_HARNESSES": "claude-code codex-cli", "WARDYN_START_HARNESS": "", "WARDYN_RUN_ID": "run1"})
	drive := filepath.Join(r.home, "drive")
	r.a.Env["WARDYN_AGENT_CONFIG_DIRS"] = drive
	for path, body := range map[string]string{
		drive + "/.claude/skills/hello/SKILL.md": "claude hello",
		drive + "/.agents/skills/hi/SKILL.md":    "codex hi",
	} {
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if code := r.a.Main([]string{"--prepare"}); code != 0 {
		t.Fatalf("exit %d: %s", code, r.stderr.String())
	}
	if _, err := os.Stat(filepath.Join(r.home, ".codex")); err != nil {
		t.Errorf("codex-cli was not prepared: %v", err)
	}
	if n := strings.Count(r.stderr.String(), " already there, "); n != 1 {
		t.Errorf("the drive was taken %d times, want once:\n%s", n, r.stderr.String())
	}
	b, err := os.ReadFile(filepath.Join(r.home, ".wardyn", agentconfig.StateFile))
	if err != nil {
		t.Fatal(err)
	}
	var st agentconfig.State
	if err := json.Unmarshal(b, &st); err != nil || st.Run != "run1" || len(st.Drives) != 1 || st.Drives[0].Installed != 2 ||
		st.Drives[0].Outcome != agentconfig.OutcomeLoaded {
		t.Errorf("state file = %s (%v), want run1's drive loaded with 2 installed", b, err)
	}
}

// A drive's skill installs on a macOS guest whose ~/.wardyn an older guest agent left unwritable to the agent with
// its CA files in it: Init gives the folder to the agent (agentWardynDir), and the installer stages there, takes
// the skill into ~/.claude/skills and records the run's outcome, which the server reads as reported.
func TestAgentConfigInstallsAfterInitGivesTheAgentWardyn(t *testing.T) {
	uid, gid := uint32(os.Getuid()), uint32(os.Getgid())
	setVar(t, &trustedOwnerUID, uid)
	r := newLaunchRig(t, map[string]string{"WARDYN_TASK_MODE": "exec", "WARDYN_RUN_ID": "run1"})
	drive := filepath.Join(r.home, "drive")
	r.a.Env["WARDYN_AGENT_CONFIG_DIRS"] = drive
	skill := drive + "/.claude/skills/hello/SKILL.md"
	if err := os.MkdirAll(filepath.Dir(skill), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(skill, []byte("drive hello"), 0o644); err != nil {
		t.Fatal(err)
	}
	wardyn := filepath.Join(r.home, ".wardyn")
	if err := os.Mkdir(wardyn, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wardyn, "ca.pem"), []byte("CA"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(wardyn, 0o555); err != nil { // root's 0755 to the agent: it cannot make a stage there
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(wardyn, 0o700) })
	if err := agentWardynDir(r.home, "/", uid, gid); err != nil {
		t.Fatal(err)
	}
	if code := r.a.Main([]string{"make test"}); code != 0 {
		t.Fatalf("exit %d: %s", code, r.stderr.String())
	}
	if b, err := os.ReadFile(r.home + "/.claude/skills/hello/SKILL.md"); err != nil || string(b) != "drive hello" {
		t.Fatalf("skill = %q, %v\n%s", b, err, r.stderr.String())
	}
	b, err := os.ReadFile(filepath.Join(wardyn, agentconfig.StateFile))
	if err != nil {
		t.Fatalf("no outcome recorded: %v\n%s", err, r.stderr.String())
	}
	var st agentconfig.State
	if err := json.Unmarshal(b, &st); err != nil || st.Run != "run1" || len(st.Drives) != 1 || st.Drives[0].Outcome != agentconfig.OutcomeLoaded {
		t.Errorf("state file = %s (%v), want run1's drive loaded", b, err)
	}
	if _, err := os.Lstat(filepath.Join(wardyn, "ca.pem")); !os.IsNotExist(err) {
		t.Errorf("the older agent's CA file is left: %v", err)
	}
}
