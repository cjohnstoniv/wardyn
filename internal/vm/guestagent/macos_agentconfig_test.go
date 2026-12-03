// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

//go:build unix

package guestagent

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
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
