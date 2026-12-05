// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

//go:build unix

package agentconfig

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// syncBuf is an Out the tests read while a late Layer may still write.
type syncBuf struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuf) Write(p []byte) (int, error) { s.mu.Lock(); defer s.mu.Unlock(); return s.b.Write(p) }
func (s *syncBuf) String() string              { s.mu.Lock(); defer s.mu.Unlock(); return s.b.String() }

func put(t *testing.T, path, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

func body(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		return "<" + err.Error() + ">"
	}
	return string(b)
}

func gone(t *testing.T, path string) {
	t.Helper()
	if _, err := os.Lstat(path); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("%s exists, want it absent", path)
	}
}

// newHome is a home with a work folder; the drive folders are made by the test.
func newHome(t *testing.T) string {
	t.Helper()
	h := filepath.Join(t.TempDir(), "agent")
	if err := os.MkdirAll(filepath.Join(h, "work"), 0o755); err != nil {
		t.Fatal(err)
	}
	return h
}

// treeSum is a digest of every path, kind and content under dir, links included, followed by nothing.
func treeSum(t *testing.T, dir string) string {
	t.Helper()
	h := sha256.New()
	_ = filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		fmt.Fprintf(h, "%s %v\n", strings.TrimPrefix(p, dir), d.Type())
		if d.Type().IsRegular() {
			b, _ := os.ReadFile(p)
			h.Write(b)
		}
		if d.Type()&fs.ModeSymlink != 0 {
			l, _ := os.Readlink(p)
			fmt.Fprintln(h, l)
		}
		return nil
	})
	return fmt.Sprintf("%x", h.Sum(nil))
}

func run(t *testing.T, o Options) (State, string) {
	t.Helper()
	var out syncBuf
	o.Out = &out
	st := Layer(o)
	return st, out.String()
}

// reset puts the bounds and seams back after a test changes them.
func reset(t *testing.T) {
	e, d, b, dl, l, p, n, g, ly, m := maxEntries, maxDepth, maxBytes, deadline, looked, publish, now, giveUp, layered, mountOf
	t.Cleanup(func() {
		maxEntries, maxDepth, maxBytes, deadline, looked, publish, now, giveUp, layered, mountOf = e, d, b, dl, l, p, n, g, ly, m
	})
}

func onlyDrive(t *testing.T, st State) Drive {
	t.Helper()
	if len(st.Drives) != 1 {
		t.Fatalf("drives = %+v, want one", st.Drives)
	}
	return st.Drives[0]
}

func TestLayerTakesTheAllowlist(t *testing.T) {
	h := newHome(t)
	d := filepath.Join(h, "drive")
	put(t, d+"/.claude/CLAUDE.md", "memory")
	put(t, d+"/.claude/skills/mine/SKILL.md", "---\nname: mine\n---\nmine")
	put(t, d+"/.claude/skills/mine/run.sh", "#!/bin/sh\n")
	_ = os.Chmod(d+"/.claude/skills/mine/run.sh", 0o755)
	put(t, d+"/.claude/agents/rev.md", "agent")
	put(t, d+"/.claude/commands/go.md", "cmd")
	put(t, d+"/.claude/settings.json", "{}")
	put(t, d+"/.claude/plugins/x/plugin.json", "{}")
	put(t, d+"/.claude/.credentials.json", "drive-cred")
	put(t, d+"/.codex/AGENTS.md", "codex")
	put(t, d+"/.codex/auth.json", "codex-cred")
	put(t, d+"/.agents/skills/cx/SKILL.md", "cx")
	put(t, h+"/.claude/.credentials.json", "cred")
	before := treeSum(t, d)

	st, out := run(t, Options{Home: h, Drives: d, Run: "run-1"})
	got := onlyDrive(t, st)
	if got.Outcome != OutcomeLoaded || got.Installed != 6 || got.Failed+got.Kept+got.Skipped != 0 {
		t.Fatalf("drive = %+v, want loaded with 6 installed\n%s", got, out)
	}
	for path, want := range map[string]string{
		"/.claude/CLAUDE.md":            "memory",
		"/.claude/skills/mine/SKILL.md": "---\nname: mine\n---\nmine",
		"/.claude/agents/rev.md":        "agent",
		"/.claude/commands/go.md":       "cmd",
		"/.codex/AGENTS.md":             "codex",
		"/.agents/skills/cx/SKILL.md":   "cx",
		"/.claude/.credentials.json":    "cred",
	} {
		if b := body(t, h+path); b != want {
			t.Errorf("%s = %q, want %q", path, b, want)
		}
	}
	if fi, err := os.Stat(h + "/.claude/skills/mine/run.sh"); err != nil || fi.Mode().Perm()&0o100 == 0 {
		t.Errorf("run.sh lost its exec bit: %v %v", fi, err)
	}
	gone(t, h+"/.claude/settings.json")
	gone(t, h+"/.claude/plugins")
	gone(t, h+"/.codex/auth.json")
	if treeSum(t, d) != before {
		t.Error("the drive changed")
	}
	ents, _ := os.ReadDir(h + "/.wardyn")
	if len(ents) != 1 || ents[0].Name() != StateFile {
		t.Errorf("~/.wardyn holds %v, want only the state file", ents)
	}
	if !strings.Contains(out, `took ".claude/CLAUDE.md" ".claude/skills/mine"`) {
		t.Errorf("output does not say what was taken:\n%s", out)
	}
	// The state file is the server's contract: exactly these keys.
	var f struct {
		V      int    `json:"v"`
		Run    string `json:"run"`
		Drives []struct {
			Path      string `json:"path"`
			Outcome   string `json:"outcome"`
			Reason    string `json:"reason"`
			Installed int    `json:"installed"`
			Kept      int    `json:"kept"`
			Skipped   int    `json:"skipped"`
			Failed    int    `json:"failed"`
		} `json:"drives"`
	}
	dec := json.NewDecoder(strings.NewReader(body(t, h+"/.wardyn/"+StateFile)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&f); err != nil || f.V != StateVersion || f.Run != "run-1" || len(f.Drives) != 1 || f.Drives[0].Installed != 6 || f.Drives[0].Path != d {
		t.Errorf("state file = %+v, %v", f, err)
	}
}

func TestLayerPrecedence(t *testing.T) {
	h := newHome(t)
	d := filepath.Join(h, "drive")
	team := filepath.Join(h, "shared", "team")
	put(t, h+"/.claude/skills/img/SKILL.md", "---\nname: imgname\n---\n")
	put(t, h+"/.claude/commands/go.md", "image go")
	put(t, h+"/.claude/agents/a.md", "---\nname: checker\n---\n")
	put(t, h+"/work/repo/.claude/skills/repo/SKILL.md", "repo")
	put(t, h+"/work/.claude/commands/top.md", "above the start folder")
	put(t, h+"/work/repo/src/x", "")
	put(t, d+"/.claude/skills/img/SKILL.md", "drive img")
	put(t, d+"/.claude/skills/go/SKILL.md", "drive go")
	put(t, d+"/.claude/skills/other/SKILL.md", "---\nname: imgname\n---\n")
	put(t, d+"/.claude/skills/repo/SKILL.md", "drive repo")
	put(t, d+"/.claude/commands/top.md", "drive top")
	put(t, d+"/.claude/agents/r2.md", "---\nname: \"checker\"\n---\n")
	put(t, d+"/.claude/agents/new.md", "---\nname: fresh\n---\n")
	// Other spellings of the same name are the same name: a space before the colon, a quoted key, a name past the
	// first 5000 bytes, an indented block, and an agent in a folder.
	put(t, d+"/.claude/agents/spaced.md", "---\nname : checker\n---\n")
	put(t, d+"/.claude/agents/quoted.md", "---\n\"name\": checker\n---\n")
	put(t, d+"/.claude/agents/late.md", "---\ndescription: "+strings.Repeat("x", 5000)+"\nname: checker\n---\n")
	put(t, d+"/.claude/agents/indented.md", "---\n  name: checker\n---\n")
	put(t, d+"/.claude/agents/sub/deeper/x.md", "---\nname: checker\n---\n")
	// An agent in a folder of the image holds its front-matter name too.
	put(t, h+"/.claude/agents/grp/y.md", "---\nname: stored\n---\n")
	put(t, d+"/.claude/agents/z.md", "---\nname: stored\n---\n")
	// A block that cannot be read for its name is not installed: text of another field that is not YAML, and a block that is not YAML.
	put(t, d+"/.claude/agents/cont.md", "---\ndescription: a\n  name: checker\n---\n")
	put(t, d+"/.claude/agents/bad.md", "---\nname: [checker\n---\n")
	put(t, d+"/.claude/skills/ok/SKILL.md", "first")
	put(t, team+"/.claude/skills/ok/SKILL.md", "second")
	put(t, team+"/.claude/skills/two/SKILL.md", "two")

	st, out := run(t, Options{Home: h, Drives: d + "," + team, Start: h + "/work/repo/src"})
	if len(st.Drives) != 2 {
		t.Fatalf("drives = %+v", st.Drives)
	}
	if got := st.Drives[0]; got.Installed != 2 || got.Skipped != 12 || got.Failed != 2 || got.Outcome != OutcomePartial {
		t.Errorf("first drive = %+v, want partial: 2 installed (new, ok), 12 skipped and 2 unreadable\n%s", got, out)
	}
	if got := st.Drives[1]; got.Installed != 1 || got.Skipped != 1 {
		t.Errorf("second drive = %+v, want two installed and ok skipped (in place from the first)\n%s", got, out)
	}
	for path, want := range map[string]string{
		"/.claude/skills/img/SKILL.md": "---\nname: imgname\n---\n",
		"/.claude/commands/go.md":      "image go",
		"/.claude/skills/ok/SKILL.md":  "first",
		"/.claude/skills/two/SKILL.md": "two",
		"/.claude/agents/new.md":       "---\nname: fresh\n---\n",
	} {
		if b := body(t, h+path); b != want {
			t.Errorf("%s = %q, want %q", path, b, want)
		}
	}
	for _, p := range []string{"/.claude/skills/go", "/.claude/skills/other", "/.claude/skills/repo", "/.claude/commands/top.md", "/.claude/agents/r2.md",
		"/.claude/agents/spaced.md", "/.claude/agents/quoted.md", "/.claude/agents/late.md", "/.claude/agents/indented.md",
		"/.claude/agents/sub", "/.claude/agents/z.md", "/.claude/agents/cont.md", "/.claude/agents/bad.md"} {
		gone(t, h+p)
	}
	if !strings.Contains(out, `the repository has its own "repo"`) || !strings.Contains(out, `"go" is already in place`) ||
		strings.Count(out, "its name cannot be read") != 2 {
		t.Errorf("output does not name the winners:\n%s", out)
	}
}

func TestLayerDestinations(t *testing.T) {
	h := newHome(t)
	d := filepath.Join(h, "drives", "mine")
	put(t, d+"/.claude/skills/s/SKILL.md", "s")
	put(t, d+"/.codex/AGENTS.md", "codex")

	st, out := run(t, Options{Home: h, Drives: d, Claude: h + "/.claude-run"})
	if got := onlyDrive(t, st); got.Installed != 2 {
		t.Fatalf("drive = %+v\n%s", got, out)
	}
	if body(t, h+"/.claude-run/skills/s/SKILL.md") != "s" {
		t.Error("CLAUDE_CONFIG_DIR ~/.claude-run is not the destination")
	}
	gone(t, h+"/.claude")

	h2 := newHome(t)
	d2 := filepath.Join(h2, "drive")
	put(t, d2+"/.claude/skills/s/SKILL.md", "s")
	put(t, d2+"/.codex/AGENTS.md", "codex")
	elsewhere := t.TempDir()
	for _, cfg := range []string{elsewhere, d2 + "/.claude"} {
		st, out = run(t, Options{Home: h2, Drives: d2, Claude: cfg})
		if got := onlyDrive(t, st); got.Outcome != OutcomePartial || got.Failed != 1 {
			t.Errorf("CLAUDE_CONFIG_DIR %s: drive = %+v, want the Claude entry not installed\n%s", cfg, got, out)
		}
	}
	if ents, _ := os.ReadDir(elsewhere); len(ents) != 0 {
		t.Errorf("something was installed outside the home: %v", ents)
	}
	if body(t, h2+"/.codex/AGENTS.md") != "codex" {
		t.Error("the Codex entry was not installed beside a refused Claude folder")
	}
}

func TestLayerRefusesPaths(t *testing.T) {
	h := newHome(t)
	put(t, h+"/drives/a/b/.claude/CLAUDE.md", "x")
	put(t, h+"/other/.claude/CLAUDE.md", "x")
	for _, p := range []string{"relative", h + "/drives/../other", h + "/other", h + "/drives/Bad_Slug", h + "/drives/a/b", h + "/drives/missing", h + "/drive"} {
		st, out := run(t, Options{Home: h, Drives: p})
		if got := onlyDrive(t, st); got.Outcome != OutcomeRefused || got.Reason != ReasonPath {
			t.Errorf("%q: drive = %+v, want refused path\n%s", p, got, out)
		}
	}
	gone(t, h+"/.claude")
}

func TestLayerRefusesLinksAndSpecialFiles(t *testing.T) {
	cases := map[string]func(t *testing.T, h, d string){
		"a link where .claude belongs": func(t *testing.T, h, d string) {
			put(t, h+"/real/skills/s/SKILL.md", "s")
			_ = os.RemoveAll(d + "/.claude")
			if err := os.Symlink(h+"/real", d+"/.claude"); err != nil {
				t.Fatal(err)
			}
		},
		"a link deep in a skill": func(t *testing.T, h, d string) {
			if err := os.Symlink("/etc/hostname", d+"/.claude/skills/ok/data"); err != nil {
				t.Fatal(err)
			}
		},
		"a dangling link as CLAUDE.md": func(t *testing.T, h, d string) {
			if err := os.Symlink(h+"/nowhere", d+"/.claude/CLAUDE.md"); err != nil {
				t.Fatal(err)
			}
		},
		"a FIFO in a skill": func(t *testing.T, h, d string) {
			if err := syscall.Mkfifo(d+"/.claude/skills/ok/pipe", 0o644); err != nil {
				t.Fatal(err)
			}
		},
	}
	for name, plant := range cases {
		t.Run(name, func(t *testing.T) {
			h := newHome(t)
			d := filepath.Join(h, "drive")
			put(t, d+"/.claude/skills/ok/SKILL.md", "ok")
			put(t, d+"/.codex/AGENTS.md", "codex")
			plant(t, h, d)
			done := make(chan State, 1)
			go func() { st, _ := run(t, Options{Home: h, Drives: d}); done <- st }()
			select {
			case st := <-done:
				if got := onlyDrive(t, st); got.Outcome != OutcomeRefused || got.Reason != ReasonLink {
					t.Errorf("drive = %+v, want refused link", got)
				}
			case <-time.After(10 * time.Second):
				t.Fatal("Layer blocked")
			}
			gone(t, h+"/.claude")
			gone(t, h+"/.codex")
		})
	}
	t.Run("the drive root is a link", func(t *testing.T) {
		h := newHome(t)
		put(t, h+"/real/.claude/CLAUDE.md", "x")
		_ = os.MkdirAll(h+"/drives", 0o755)
		if err := os.Symlink(h+"/real", h+"/drives/x"); err != nil {
			t.Fatal(err)
		}
		st, _ := run(t, Options{Home: h, Drives: h + "/drives/x"})
		if got := onlyDrive(t, st); got.Reason != ReasonLink {
			t.Errorf("drive = %+v, want refused link", got)
		}
	})
}

func TestLayerLimits(t *testing.T) {
	cases := map[string]struct {
		set    func()
		plant  func(t *testing.T, d string)
		reason string
	}{
		"bytes counted while copied": {func() { maxBytes = 10 }, func(t *testing.T, d string) {
			put(t, d+"/.claude/skills/big/SKILL.md", strings.Repeat("x", 11))
		}, ReasonLimit},
		"folders only": {func() { maxEntries = 50 }, func(t *testing.T, d string) {
			for i := range 60 {
				_ = os.MkdirAll(fmt.Sprintf("%s/.claude/skills/many/%d", d, i), 0o755)
			}
		}, ReasonLimit},
		"depth": {func() { maxDepth = 3 }, func(t *testing.T, d string) {
			put(t, d+"/.claude/skills/deep/a/b/c/d/SKILL.md", "x")
		}, ReasonLimit},
		"deadline": {func() {
			start, calls := time.Now(), 0
			now = func() time.Time { // the home opens on the first read of the clock; the walk is past the deadline
				calls++
				if calls == 1 {
					return start
				}
				return start.Add(2 * deadline)
			}
		}, func(t *testing.T, d string) {}, ReasonDeadline},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			reset(t)
			h := newHome(t)
			d := filepath.Join(h, "drive")
			put(t, d+"/.claude/skills/ok/SKILL.md", "ok")
			c.plant(t, d)
			o := Options{Home: h, Drives: d}
			c.set()
			st, out := run(t, o)
			if got := onlyDrive(t, st); got.Outcome != OutcomeRefused || got.Reason != c.reason {
				t.Errorf("drive = %+v, want refused %s\n%s", got, c.reason, out)
			}
			gone(t, h+"/.claude/skills/ok")
		})
	}
}

func TestLayerUnreadableSubtree(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads a mode-000 folder")
	}
	h := newHome(t)
	d := filepath.Join(h, "drive")
	put(t, d+"/.claude/skills/ok/SKILL.md", "ok")
	put(t, d+"/.claude/skills/shut/inner/x", "x")
	_ = os.Chmod(d+"/.claude/skills/shut/inner", 0)
	t.Cleanup(func() { _ = os.Chmod(d+"/.claude/skills/shut/inner", 0o755) })
	st, _ := run(t, Options{Home: h, Drives: d})
	if got := onlyDrive(t, st); got.Reason != ReasonUnreadable {
		t.Errorf("drive = %+v, want refused unreadable", got)
	}
	gone(t, h+"/.claude/skills/ok")
}

func TestLayerChangedWhileRead(t *testing.T) {
	swaps := map[string]func(t *testing.T, p string){
		"a file becomes a link": func(t *testing.T, p string) { _ = os.Remove(p); _ = os.Symlink("/etc/hostname", p) },
		"a file becomes a FIFO": func(t *testing.T, p string) { _ = os.Remove(p); _ = syscall.Mkfifo(p, 0o644) },
		"a folder becomes a link": func(t *testing.T, p string) {
			_ = os.RemoveAll(filepath.Dir(p))
			_ = os.Symlink("/etc", filepath.Dir(p))
		},
	}
	for name, swap := range swaps {
		t.Run(name, func(t *testing.T) {
			reset(t)
			h := newHome(t)
			d := filepath.Join(h, "drive")
			put(t, d+"/.claude/skills/s/SKILL.md", "s")
			target, at := d+"/.claude/skills/s/SKILL.md", ".claude/skills/s/SKILL.md"
			if strings.HasPrefix(name, "a folder") {
				at = ".claude/skills/s"
			}
			looked = func(rel string) {
				if rel == at {
					swap(t, target)
				}
			}
			done := make(chan State, 1)
			go func() { st, _ := run(t, Options{Home: h, Drives: d}); done <- st }()
			select {
			case st := <-done:
				if got := onlyDrive(t, st); got.Outcome != OutcomeRefused || got.Reason != ReasonChanged {
					t.Errorf("drive = %+v, want refused changed", got)
				}
			case <-time.After(10 * time.Second):
				t.Fatal("Layer blocked")
			}
			gone(t, h+"/.claude/skills/s")
		})
	}
}

func TestLayerNeverReplaces(t *testing.T) {
	reset(t)
	h := newHome(t)
	d := filepath.Join(h, "drive")
	put(t, d+"/.claude/CLAUDE.md", "drive memory")
	put(t, d+"/.claude/skills/race/SKILL.md", "drive")
	put(t, d+"/.codex/AGENTS.md", "codex")
	outside := t.TempDir()
	_ = os.MkdirAll(h+"/.claude", 0o700)
	if err := os.Symlink(h+"/nowhere", h+"/.claude/CLAUDE.md"); err != nil { // a dangling link stays as it is
		t.Fatal(err)
	}
	publish = func(dest string) error { // another start installs race first
		if dest == ".claude/skills/race" {
			put(t, h+"/.claude/skills/race/SKILL.md", "theirs")
		}
		return nil
	}
	st, out := run(t, Options{Home: h, Drives: d})
	if got := onlyDrive(t, st); got.Kept != 2 || got.Installed != 1 || got.Outcome != OutcomeLoaded {
		t.Errorf("drive = %+v, want CLAUDE.md and race kept, AGENTS.md installed\n%s", got, out)
	}
	if l, _ := os.Readlink(h + "/.claude/CLAUDE.md"); l != h+"/nowhere" {
		t.Errorf("the dangling link was replaced: %q", l)
	}
	gone(t, h+"/nowhere")
	if body(t, h+"/.claude/skills/race/SKILL.md") != "theirs" {
		t.Error("an entry that appeared before the rename was replaced")
	}

	// A link where the skills folder belongs is never installed through.
	h2 := newHome(t)
	d2 := filepath.Join(h2, "drive")
	put(t, d2+"/.claude/skills/s/SKILL.md", "s")
	put(t, d2+"/.codex/AGENTS.md", "codex")
	_ = os.MkdirAll(h2+"/.claude", 0o700)
	if err := os.Symlink(outside, h2+"/.claude/skills"); err != nil {
		t.Fatal(err)
	}
	publish = func(string) error { return nil }
	st, out = run(t, Options{Home: h2, Drives: d2})
	if got := onlyDrive(t, st); got.Outcome != OutcomePartial || got.Failed != 1 || got.Installed != 1 {
		t.Errorf("drive = %+v, want the skill not installed and AGENTS.md installed\n%s", got, out)
	}
	if ents, _ := os.ReadDir(outside); len(ents) != 0 {
		t.Errorf("installed through a link: %v", ents)
	}
}

func TestLayerFailureAfterFirstPublishThenRetry(t *testing.T) {
	reset(t)
	h := newHome(t)
	d := filepath.Join(h, "drive")
	put(t, d+"/.claude/skills/a/SKILL.md", "a")
	put(t, d+"/.claude/skills/b/SKILL.md", "b")
	publish = func(dest string) error {
		if dest == ".claude/skills/b" {
			return errors.New("injected")
		}
		return nil
	}
	st, out := run(t, Options{Home: h, Drives: d})
	if got := onlyDrive(t, st); got.Outcome != OutcomePartial || got.Installed != 1 || got.Failed != 1 {
		t.Fatalf("drive = %+v, want a installed, b failed\n%s", got, out)
	}
	var saved State
	if err := json.Unmarshal([]byte(body(t, h+"/.wardyn/"+StateFile)), &saved); err != nil || saved.Drives[0].Outcome != OutcomePartial {
		t.Errorf("state file = %+v, %v, want partial", saved, err)
	}
	gone(t, h+"/.claude/skills/b")
	put(t, d+"/.claude/skills/a/SKILL.md", "a changed on the drive")

	publish = func(string) error { return nil }
	st, out = run(t, Options{Home: h, Drives: d})
	if got := onlyDrive(t, st); got.Outcome != OutcomeLoaded || got.Installed != 1 || got.Skipped != 1 {
		t.Errorf("retry: drive = %+v, want b installed and a kept\n%s", got, out)
	}
	if body(t, h+"/.claude/skills/a/SKILL.md") != "a" {
		t.Error("the retry replaced an entry already in place")
	}
}

func TestLayerConcurrentStarts(t *testing.T) {
	h := newHome(t)
	d := filepath.Join(h, "drive")
	for i := range 20 {
		put(t, fmt.Sprintf("%s/.claude/skills/s%d/SKILL.md", d, i), "s")
	}
	var wg sync.WaitGroup
	sts := make([]State, 2)
	for i := range sts {
		wg.Add(1)
		go func() { defer wg.Done(); sts[i], _ = run(t, Options{Home: h, Drives: d}) }()
	}
	wg.Wait()
	installed := 0
	for _, st := range sts {
		got := onlyDrive(t, st)
		if got.Failed != 0 {
			t.Errorf("a start failed entries: %+v", got)
		}
		installed += got.Installed
	}
	ents, _ := os.ReadDir(h + "/.claude/skills")
	if installed != 20 || len(ents) != 20 {
		t.Errorf("installed %d times and %d entries, want 20 each", installed, len(ents))
	}
	if ents, _ := os.ReadDir(h + "/.wardyn"); len(ents) != 1 {
		t.Errorf("~/.wardyn holds %v, want only the state file", ents)
	}
}

func TestLayerSweepsOldStages(t *testing.T) {
	h := newHome(t)
	outside := t.TempDir()
	put(t, outside+"/keep", "keep")
	w := h + "/.wardyn/"
	oldStage, newStage, lnk := w+"agent-config.0123456789abcdef", w+"agent-config.fedcba9876543210", w+"agent-config.00000000000000aa"
	put(t, oldStage+"/0/x", "x")
	put(t, newStage+"/0/x", "x")
	put(t, w+StateFile+".0123456789abcdef", "{}")
	// Old entries the installer never makes: a similar name, a state file's name with other text, a file by a
	// stage's name and a link by one. Each is left as it is.
	put(t, w+"agent-config.old/0/x", "x")
	put(t, w+StateFile+".keep", "{}")
	put(t, w+"agent-config.00000000000000bb", "file")
	if err := os.Symlink(outside, lnk); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-2 * staleStage)
	ts := []unix.Timespec{unix.NsecToTimespec(old.UnixNano()), unix.NsecToTimespec(old.UnixNano())}
	for _, p := range []string{oldStage, w + StateFile + ".0123456789abcdef", w + "agent-config.old", w + StateFile + ".keep", w + "agent-config.00000000000000bb", lnk} {
		if err := unix.UtimesNanoAt(unix.AT_FDCWD, p, ts, unix.AT_SYMLINK_NOFOLLOW); err != nil {
			t.Fatal(err)
		}
	}
	d := filepath.Join(h, "drive")
	put(t, d+"/.claude/CLAUDE.md", "m")
	run(t, Options{Home: h, Drives: d})
	gone(t, oldStage)
	gone(t, w+StateFile+".0123456789abcdef")
	if body(t, newStage+"/0/x") != "x" {
		t.Error("a stage another start may hold was removed")
	}
	for _, p := range []string{w + "agent-config.old/0/x", w + StateFile + ".keep", w + "agent-config.00000000000000bb"} {
		if _, err := os.Stat(p); err != nil {
			t.Errorf("the sweep removed %s, which the installer never makes", p)
		}
	}
	if _, err := os.Lstat(lnk); err != nil || body(t, outside+"/keep") != "keep" {
		t.Errorf("the sweep removed or followed a link by a stage's name: %v", err)
	}
}

// An old stage holding more than the bound is left whole, an old stage after it is still swept, and the drive is
// still taken.
func TestLayerSweepLeavesAnOversizedStage(t *testing.T) {
	reset(t)
	h := newHome(t)
	stage, later := h+"/.wardyn/agent-config.0123456789abcdef", h+"/.wardyn/agent-config.fedcba9876543210"
	for i := range 6 {
		put(t, fmt.Sprintf("%s/0/f%d", stage, i), "x")
	}
	put(t, later+"/x", "x")
	old := time.Now().Add(-2 * staleStage)
	_ = os.Chtimes(stage, old, old)
	_ = os.Chtimes(later, old, old)
	d := filepath.Join(h, "drive")
	put(t, d+"/.claude/CLAUDE.md", "m")
	maxEntries = 4
	st, out := run(t, Options{Home: h, Drives: d})
	if got := onlyDrive(t, st); got.Outcome != OutcomeLoaded || got.Installed != 1 {
		t.Errorf("drive = %+v, want CLAUDE.md installed\n%s", got, out)
	}
	if ents, _ := os.ReadDir(stage + "/0"); len(ents) != 6 {
		t.Errorf("the oversized stage holds %d of its 6 files, want it left whole", len(ents))
	}
	gone(t, later)
}

func TestLayerNothingAsked(t *testing.T) {
	h := newHome(t)
	if st, out := run(t, Options{Home: h}); len(st.Drives) != 0 || out != "" {
		t.Errorf("no drives: %+v %q", st, out)
	}
	gone(t, h+"/.wardyn")
}

func TestLayerSecondStartChangesNothing(t *testing.T) {
	h := newHome(t)
	d := filepath.Join(h, "drive")
	put(t, d+"/.claude/skills/s/SKILL.md", "s")
	put(t, d+"/.claude/CLAUDE.md", "m")
	run(t, Options{Home: h, Drives: d})
	before := treeSum(t, h+"/.claude")
	st, out := run(t, Options{Home: h, Drives: d})
	if got := onlyDrive(t, st); got.Installed != 0 || got.Outcome != OutcomeLoaded || got.Kept+got.Skipped != 2 {
		t.Errorf("second start: %+v\n%s", got, out)
	}
	if treeSum(t, h+"/.claude") != before {
		t.Error("a second start changed what was in place")
	}
}

func TestRunGivesUpOnAStuckDrive(t *testing.T) {
	reset(t)
	deadline, giveUp = 50*time.Millisecond, 50*time.Millisecond
	h := newHome(t)
	d := filepath.Join(h, "drive")
	put(t, d+"/.claude/skills/s/SKILL.md", "s")
	released := make(chan struct{})
	finished := make(chan struct{})
	looked = func(string) { <-released }
	ended := make(chan struct{})
	layered = func() { close(ended) }
	var out syncBuf
	start := time.Now()
	go func() { defer close(finished); Run(Options{Home: h, Drives: d, Out: &out}) }()
	select {
	case <-finished:
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not give up")
	}
	if time.Since(start) > 2*time.Second || !strings.Contains(out.String(), "gave up") {
		t.Errorf("Run took %s and said %q", time.Since(start), out.String())
	}
	close(released) // the late walk now sees the deadline passed and takes nothing
	waitFor(t, func() bool { return strings.Contains(out.String(), "nothing taken") })
	waitFor(t, func() bool { _, err := os.Stat(h + "/.wardyn/" + StateFile); return err == nil })
	gone(t, h+"/.claude/skills/s")
	// The abandoned layer still reads the bounds this test's cleanup puts back: wait for it to end first.
	select {
	case <-ended:
	case <-time.After(5 * time.Second):
		t.Fatal("the abandoned layer did not end")
	}
}

func waitFor(t *testing.T, ok func() bool) {
	t.Helper()
	for range 200 {
		if ok() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("timed out")
}

// A drive holding only a folder is past the deadline too: the walk checks the clock at each entry, not only after
// a file's bytes.
func TestLayerDeadlineAtAFolder(t *testing.T) {
	reset(t)
	h := newHome(t)
	d := filepath.Join(h, "drive")
	if err := os.MkdirAll(d+"/.claude/skills/empty", 0o755); err != nil {
		t.Fatal(err)
	}
	start, calls := time.Now(), 0
	now = func() time.Time {
		calls++
		if calls == 1 {
			return start
		}
		return start.Add(2 * deadline)
	}
	st, out := run(t, Options{Home: h, Drives: d})
	if got := onlyDrive(t, st); got.Outcome != OutcomeRefused || got.Reason != ReasonDeadline {
		t.Errorf("drive = %+v, want refused %s\n%s", got, ReasonDeadline, out)
	}
}

// The stage is private to the agent while it holds a drive's files.
func TestLayerStageIsPrivate(t *testing.T) {
	reset(t)
	h := newHome(t)
	d := filepath.Join(h, "drive")
	put(t, d+"/.claude/skills/ok/SKILL.md", "ok")
	var modes []os.FileMode
	publish = func(string) error {
		stages, _ := filepath.Glob(h + "/.wardyn/agent-config.*")
		for _, s := range stages {
			if fi, err := os.Stat(s); err == nil {
				modes = append(modes, fi.Mode().Perm())
			}
		}
		return nil
	}
	run(t, Options{Home: h, Drives: d})
	if len(modes) == 0 {
		t.Fatal("no stage seen while installing")
	}
	for _, m := range modes {
		if m != 0o700 {
			t.Errorf("stage mode = %o, want 700", m)
		}
	}
}

// A folder the install would make on another mount than the home is refused.
func TestLayerFolderOnAnotherFilesystem(t *testing.T) {
	h := newHome(t)
	hm, err := openHome(Options{Home: h, Out: io.Discard})
	if err != nil {
		t.Fatal(err)
	}
	defer hm.close()
	fd, err := hm.folder(".claude/skills")
	if err != nil {
		t.Fatalf("same mount: %v", err)
	}
	_ = unix.Close(fd)
	hm.mnt.dev++
	if fd, err = hm.folder(".claude/skills"); err == nil || !strings.Contains(err.Error(), "not on the home's mount") {
		_ = unix.Close(fd)
		t.Errorf("folder on another mount: err = %v, want the mount refusal", err)
	}
}

// A parent found on another mount is refused before anything is made in it: no folder of the destination is left
// behind.
func TestLayerFolderUnderAnotherFilesystemMakesNothing(t *testing.T) {
	h := newHome(t)
	hm, err := openHome(Options{Home: h, Out: io.Discard})
	if err != nil {
		t.Fatal(err)
	}
	defer hm.close()
	hm.mnt.dev++
	if fd, err := hm.folder(".claude/skills"); err == nil || !strings.Contains(err.Error(), "not on the home's mount") {
		_ = unix.Close(fd)
		t.Errorf("parent on another mount: err = %v, want the mount refusal", err)
	}
	gone(t, h+"/.claude")
}

// foreign makes each folder at paths look as if it were on another mount than the home: another device, or with
// alias the home's own device under another mount ID, as a bind mount of a folder of the home's filesystem is.
func foreign(t *testing.T, alias bool, paths ...string) {
	t.Helper()
	reset(t)
	inos := map[uint64]bool{}
	for _, p := range paths {
		var st unix.Stat_t
		if err := unix.Lstat(p, &st); err != nil {
			t.Fatal(err)
		}
		inos[uint64(st.Ino)] = true
	}
	real := mountOf
	mountOf = func(fd int) (mount, error) {
		m, err := real(fd)
		var st unix.Stat_t
		if err == nil && unix.Fstat(fd, &st) == nil && inos[uint64(st.Ino)] {
			if alias {
				m.id += "-bind"
			} else {
				m.dev++
			}
		}
		return m, err
	}
}

// A destination whose parent is on another mount is refused before anything is made under it, with the folder
// the entry goes in still missing; the drive's other entries are installed. With ~/.wardyn on another mount, no
// stage and no state file is made, and nothing is installed.
func TestLayerForeignParentWithAMissingChildMakesNothing(t *testing.T) {
	h := newHome(t)
	d := filepath.Join(h, "drive")
	put(t, d+"/.claude/skills/s/SKILL.md", "s")
	put(t, d+"/.claude/agents/a.md", "a")
	put(t, d+"/.agents/skills/c/SKILL.md", "c")
	if err := os.Mkdir(h+"/.claude", 0o700); err != nil {
		t.Fatal(err)
	}
	foreign(t, false, h+"/.claude")
	before := treeSum(t, h+"/.claude")
	st, out := run(t, Options{Home: h, Drives: d})
	gone(t, h+"/.claude/skills")
	gone(t, h+"/.claude/agents")
	if treeSum(t, h+"/.claude") != before {
		t.Error("something was made under the parent on another mount")
	}
	if dr := onlyDrive(t, st); dr.Outcome != OutcomePartial || dr.Installed != 1 || dr.Failed != 2 {
		t.Errorf("drive = %+v, want partial, 1 installed, 2 not\n%s", dr, out)
	}
	if !strings.Contains(out, `~/.claude/skills is not on the home's mount`) {
		t.Errorf("the refusal is not said:\n%s", out)
	}
	if body(t, h+"/.agents/skills/c/SKILL.md") != "c" {
		t.Error("the entry under the home's own mount was not installed")
	}

	h = newHome(t)
	d = filepath.Join(h, "drive")
	put(t, d+"/.claude/skills/s/SKILL.md", "s")
	if err := os.Mkdir(h+"/.wardyn", 0o700); err != nil {
		t.Fatal(err)
	}
	foreign(t, false, h+"/.wardyn")
	st, out = run(t, Options{Home: h, Drives: d})
	if len(st.Drives) != 0 || !strings.Contains(out, `~/.wardyn is not on the home's mount`) {
		t.Errorf("~/.wardyn on another mount: drives = %+v\n%s", st.Drives, out)
	}
	if names, _ := os.ReadDir(h + "/.wardyn"); len(names) != 0 {
		t.Errorf("~/.wardyn on another mount holds %v", names)
	}
	gone(t, h+"/.claude")
}

// A folder on the home's own device that is another mount, as a bind mount of a folder of the home's
// filesystem is, is refused like a drive: nothing is installed in it.
func TestLayerSameDeviceAliasIsRefused(t *testing.T) {
	h := newHome(t)
	d := filepath.Join(h, "drive")
	put(t, d+"/.claude/skills/s/SKILL.md", "s")
	put(t, d+"/.claude/commands/c.md", "c")
	if err := os.MkdirAll(h+"/.claude/skills", 0o700); err != nil {
		t.Fatal(err)
	}
	foreign(t, true, h+"/.claude/skills")
	st, out := run(t, Options{Home: h, Drives: d})
	gone(t, h+"/.claude/skills/s")
	if dr := onlyDrive(t, st); dr.Outcome != OutcomePartial || dr.Installed != 1 || dr.Failed != 1 {
		t.Errorf("drive = %+v, want partial, 1 installed, 1 not\n%s", dr, out)
	}
	if !strings.Contains(out, `~/.claude/skills is not on the home's mount`) {
		t.Errorf("the refusal is not said:\n%s", out)
	}
	if body(t, h+"/.claude/commands/c.md") != "c" {
		t.Error("the entry beside the alias was not installed")
	}
}

// The sweep never removes anything from an old stage that is another mount.
func TestLayerSweepNeverEntersAnotherMount(t *testing.T) {
	h := newHome(t)
	stage := h + "/.wardyn/agent-config.0123456789abcdef"
	put(t, stage+"/0/x", "x")
	old := time.Now().Add(-2 * staleStage)
	ts := []unix.Timespec{unix.NsecToTimespec(old.UnixNano()), unix.NsecToTimespec(old.UnixNano())}
	if err := unix.UtimesNanoAt(unix.AT_FDCWD, stage, ts, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		t.Fatal(err)
	}
	foreign(t, true, stage)
	d := filepath.Join(h, "drive")
	put(t, d+"/.claude/CLAUDE.md", "m")
	run(t, Options{Home: h, Drives: d})
	if body(t, stage+"/0/x") != "x" {
		t.Error("the sweep removed what is on another mount")
	}
}

// nameProbes are front matters that hold a name in a way a strict YAML read can lose. readable is whether the
// block parses and gives name; the rest cannot be read as YAML, so only a line scan finds the name.
var nameProbes = []struct {
	label    string
	body     string
	name     string
	readable bool
}{
	{"a second name key", "---\nname: deploy\nname: other\n---\n", "deploy", false},
	{"an unclosed flow list", "---\nname: deploy\nallowed-tools: [Bash\n---\n", "deploy", false},
	{"a glob", "---\nname: deploy\npaths: **/*.{ts,tsx}\n---\n", "deploy", false},
	{"a colon in a description", "---\nname: deploy\ndescription: use when: asked\n---\n", "deploy", false},
	{"a leading BOM", "\ufeff---\nname: deploy\n---\n", "deploy", true},
	{"70000 bytes before the name", "---\ndescription: " + strings.Repeat("x", 70000) + "\nname: deploy\n---\n", "deploy", false},
	{"a date as the name", "---\nname: 2024-01-01\n---\n", "2024-01-01", true},
	{"a number as the name", "---\nname: 42\n---\n", "42", true},
	{"a list as the name", "---\nname: [deploy]\n---\n", "[deploy]", false},
	{"a float in exponent form as the name", "---\nname: 1e3\n---\n", "1e3", true},
	{"a hex number as the name", "---\nname: 0x10\n---\n", "0x10", true},
	{"a bool as the name", "---\nname: True\n---\n", "True", true},
	// Claude Code's fence takes any whitespace after the opening --- and closes at the first --- anywhere, so
	// these blocks name deploy for it while a whole-line fence finds another block or none.
	{"an indented close", "---\nname: deploy\ndescription: d\n ---\nbody\n", "deploy", false},
	{"a close inside a line", "---\nname: deploy\ndescription: d ---\nbody\n", "deploy", false},
	{"a close followed by text", "---\nname: deploy\ndescription: d\n---x\nbody\n", "deploy", false},
	{"an open followed by NBSP", "---\u00a0\nname: deploy\ndescription: d\n---\nbody\n", "deploy", false},
	{"an open followed by a form feed", "---\f\nname: deploy\ndescription: d\n---\nbody\n", "deploy", false},
	{"an open followed by a vertical tab", "---\v\nname: deploy\ndescription: d\n---\nbody\n", "deploy", false},
	{"an open followed by CR CR LF", "---\r\r\nname: deploy\r\ndescription: d\r\n---\r\nbody\n", "deploy", false},
	{"an open followed by a BOM", "---\ufeff\nname: deploy\ndescription: d\n---\nbody\n", "deploy", false},
	{"a close followed by NBSP", "---\nname: deploy\ndescription: d\n---\u00a0\nbody\n", "deploy", false},
	{"a --- inside a quoted value", "---\ndescription: \"abc\nname: deploy\nfoo: --- more\"\n---\nbody\n", "deploy", false},
	{"a second document", "---\ndescription: d\n...\nname: deploy\n---\nbody\n", "deploy", false},
}

// A staged entry whose block cannot be read for its name is not installed by its file or folder name, and is
// counted as not installed: a drive of only that entry is refused as unreadable. One that reads is installed
// under its own name.
func TestLayerDriveRefusesAnUnreadableName(t *testing.T) {
	shapes := map[string]string{"an agent": ".claude/agents/probe.md", "an agent in a folder": ".claude/agents/grp/probe.md", "a skill": ".claude/skills/probe/SKILL.md"}
	for _, p := range nameProbes {
		for shape, rel := range shapes {
			t.Run(p.label+" in "+shape, func(t *testing.T) {
				h := newHome(t)
				d := filepath.Join(h, "drive")
				put(t, d+"/"+rel, p.body)
				st, out := run(t, Options{Home: h, Drives: d})
				got := onlyDrive(t, st)
				want, said := Drive{Outcome: OutcomeLoaded, Installed: 1}, false
				if !p.readable {
					want, said = Drive{Outcome: OutcomeRefused, Reason: ReasonUnreadable, Failed: 1}, true
				}
				if got.Outcome != want.Outcome || got.Reason != want.Reason || got.Installed != want.Installed || got.Skipped != 0 || got.Failed != want.Failed {
					t.Fatalf("drive = %+v, want %+v\n%s", got, want, out)
				}
				if strings.Contains(out, "its name cannot be read") != said {
					t.Errorf("output = %q, want the reason said: %v", out, said)
				}
			})
		}
	}
	long := "---\nname: deploy\n" + strings.Repeat("# x\n", 20000) // 80000 bytes, never closed
	for name, c := range map[string]struct {
		body string
		want Drive
	}{
		"a block unclosed past the bound":  {long, Drive{Failed: 1}},
		"a file unclosed inside the bound": {"---\nname: deploy\n# never closed\n", Drive{Failed: 1}},
		"a blank line after the open":      {"---\n\nname: deploy\n---\n", Drive{Failed: 1}},
		"an open followed by text":         {"---x\nname: deploy\n---\n", Drive{Failed: 1}},
		"an empty block":                   {"---\n---\n", Drive{Installed: 1}},
		"a block of only a comment":        {"---\n# c\n---\n", Drive{Installed: 1}},
		"a block that is a scalar":         {"---\ndeploy\n---\n", Drive{Failed: 1}},
		"an alias as a key":                {"---\nx: &k name\n*k : deploy\n---\n", Drive{Failed: 1}},
		"a merge key":                      {"---\nx: &a {name: deploy}\n<<: *a\n---\n", Drive{Failed: 1}},
		"more keys than the bound":         {"---\n" + strings.Repeat("k: 1\n", maxKeys+1) + "---\n", Drive{Failed: 1}},
		"keys at the bound":                {"---\n" + manyKeys(maxKeys) + "---\n", Drive{Installed: 1}},
		"a rule that is not front matter":  {"text\n---\nname: [x\n---\n", Drive{Installed: 1}},
		"front matter with no name":        {"---\ndescription: d\n---\n", Drive{Installed: 1}},
		"an empty name":                    {"---\nname:\n---\n", Drive{Installed: 1}},
	} {
		t.Run(name, func(t *testing.T) {
			h := newHome(t)
			d := filepath.Join(h, "drive")
			put(t, d+"/.claude/agents/probe.md", c.body)
			st, out := run(t, Options{Home: h, Drives: d})
			if got := onlyDrive(t, st); got.Installed != c.want.Installed || got.Skipped != 0 || got.Failed != c.want.Failed {
				t.Errorf("drive = %+v, want %+v\n%s", got, c.want, out)
			}
		})
	}
}

// A CLAUDE.md or AGENTS.md that is a folder is not taken, and a later drive's plain file is installed in its place.
func TestLayerMemoryFileMustBeAFile(t *testing.T) {
	for _, rel := range []string{".claude/CLAUDE.md", ".codex/AGENTS.md"} {
		t.Run(rel, func(t *testing.T) {
			h := newHome(t)
			d, team := filepath.Join(h, "drive"), filepath.Join(h, "shared", "team")
			put(t, d+"/"+rel+"/x", "folder")
			put(t, team+"/"+rel, "file")
			st, out := run(t, Options{Home: h, Drives: d + "," + team})
			if len(st.Drives) != 2 {
				t.Fatalf("drives = %+v", st.Drives)
			}
			if got := st.Drives[0]; got.Outcome != OutcomeRefused || got.Reason != ReasonUnreadable || got.Failed != 1 || got.Installed != 0 {
				t.Errorf("first drive = %+v, want the folder refused as unreadable\n%s", got, out)
			}
			if got := st.Drives[1]; got.Outcome != OutcomeLoaded || got.Installed != 1 {
				t.Errorf("second drive = %+v, want its file installed\n%s", got, out)
			}
			if b := body(t, h+"/"+rel); b != "file" || !strings.Contains(out, "it is a folder, not a plain file") {
				t.Errorf("~/%s = %q, want the second drive's file, with the folder's reason said\n%s", rel, b, out)
			}
		})
	}
}

// A drive whose entries are an unreadable one and one already in place is partial, not loaded: the unreadable
// entry is counted as not installed, never as already there.
func TestLayerUnreadableBesideExistingIsPartial(t *testing.T) {
	h := newHome(t)
	d := filepath.Join(h, "drive")
	put(t, h+"/.claude/agents/held.md", "---\nname: held\n---\n")
	put(t, d+"/.claude/agents/held.md", "---\nname: held\n---\n")
	put(t, d+"/.claude/agents/probe.md", "---\nname: [x\n---\n")
	st, out := run(t, Options{Home: h, Drives: d})
	if got := onlyDrive(t, st); got.Outcome != OutcomePartial || got.Reason != "" || got.Skipped != 1 || got.Failed != 1 || got.Installed+got.Kept != 0 {
		t.Errorf("drive = %+v, want partial with one skipped and one not installed\n%s", got, out)
	}
}

// An entry already in place, or the repository's, holds its name whatever the spelling: a block that does not
// parse is scanned line by line, a BOM is dropped and a date or number is its text. The drive entry carries the
// same name, quoted, and loses to it. (A block cut at the in-place bound is not read in full, whatever names it
// shows: TestLayerIncompleteInPlaceAgentsInstallNothing.)
func TestLayerInPlaceAndRepoNamesSurviveTheirSpelling(t *testing.T) {
	for _, p := range nameProbes {
		t.Run(p.label, func(t *testing.T) {
			h := newHome(t)
			d := filepath.Join(h, "drive")
			put(t, h+"/.claude/agents/held.md", p.body)
			put(t, h+"/.claude/skills/held/SKILL.md", p.body)
			put(t, h+"/work/.claude/skills/held/SKILL.md", p.body)
			same := fmt.Sprintf("---\nname: %q\n---\n", p.name)
			put(t, d+"/.claude/agents/a.md", same)
			put(t, d+"/.claude/skills/b/SKILL.md", same)
			put(t, d+"/.claude/commands/c.md", "c")
			st, out := run(t, Options{Home: h, Drives: d})
			if got := onlyDrive(t, st); got.Installed != 1 || got.Skipped != 2 {
				t.Fatalf("drive = %+v, want the agent and the skill skipped\n%s", got, out)
			}
			if !strings.Contains(out, `the repository has its own "`+p.name+`"`) || !strings.Contains(out, `"`+p.name+`" is already in place`) {
				t.Errorf("output does not name %q as the winner:\n%s", p.name, out)
			}
		})
	}
}

// The names of nested agents in place count against the drive's one bound, not one bound per folder.
func TestLayerNestedAgentsShareOneBound(t *testing.T) {
	reset(t)
	h := newHome(t)
	d := filepath.Join(h, "drive")
	for _, g := range []string{"g1", "g2"} {
		for _, f := range []string{"a.md", "b.md"} {
			put(t, h+"/.claude/agents/"+g+"/"+f, "x")
		}
	}
	put(t, d+"/.claude/agents/new.md", "---\nname: fresh\n---\n")
	maxEntries = 5
	st, out := run(t, Options{Home: h, Drives: d})
	if got := onlyDrive(t, st); got.Failed != 1 || got.Installed != 0 || !strings.Contains(out, "what is in place cannot be read") {
		t.Errorf("drive = %+v, want the bound reached over both folders\n%s", got, out)
	}
	maxEntries = 100
	if st, out = run(t, Options{Home: h, Drives: d}); onlyDrive(t, st).Installed != 1 {
		t.Errorf("drive = %+v, want it installed within the bound\n%s", st.Drives, out)
	}
}

// What the drive gives and what is in place share the drive's one bound: each fits it alone, not together.
func TestLayerDriveAndInPlaceShareOneBound(t *testing.T) {
	reset(t)
	h := newHome(t)
	d := filepath.Join(h, "drive")
	put(t, h+"/.claude/agents/g1/a.md", "x")
	put(t, h+"/.claude/agents/g1/b.md", "x")
	put(t, d+"/.claude/agents/new.md", "---\nname: fresh\n---\n")
	maxEntries = 3
	st, out := run(t, Options{Home: h, Drives: d})
	if got := onlyDrive(t, st); got.Failed != 1 || got.Installed != 0 || !strings.Contains(out, "what is in place cannot be read") {
		t.Errorf("drive = %+v, want the bound reached over the drive and what is in place\n%s", got, out)
	}
}

// An agent in place that cannot be read in full (a folder past the depth bound, a file that cannot be read, or a
// block that runs past the read bound, with or without a name before it) keeps the drive's agents out: they are not
// installed on a partial list of the names they would compete with.
func TestLayerIncompleteInPlaceAgentsInstallNothing(t *testing.T) {
	cases := map[string]func(t *testing.T, h string){
		"a folder past the depth bound": func(t *testing.T, h string) {
			maxDepth = 2
			put(t, h+"/.claude/agents/g/h/i/x.md", "---\nname: fresh\n---\n")
		},
		"a file that cannot be read": func(t *testing.T, h string) {
			if os.Geteuid() == 0 {
				t.Skip("root reads a mode-000 file")
			}
			put(t, h+"/.claude/agents/g/x.md", "---\nname: fresh\n---\n")
			_ = os.Chmod(h+"/.claude/agents/g/x.md", 0)
		},
		"a block past the read bound with no name": func(t *testing.T, h string) {
			put(t, h+"/.claude/agents/x.md", "---\ndescription: d\n"+strings.Repeat("# x\n", 300000))
		},
		"a block past the read bound with a name before the bound": func(t *testing.T, h string) {
			put(t, h+"/.claude/agents/existing.md", "---\nmeta:\n  name: decoy\n"+strings.Repeat("# x\n", 300000)+"name: fresh\n---\n")
		},
	}
	for name, setup := range cases {
		t.Run(name, func(t *testing.T) {
			reset(t)
			h := newHome(t)
			d := filepath.Join(h, "drive")
			setup(t, h)
			put(t, d+"/.claude/agents/new.md", "---\nname: fresh\n---\n")
			put(t, d+"/.claude/commands/c.md", "c")
			st, out := run(t, Options{Home: h, Drives: d})
			if got := onlyDrive(t, st); got.Outcome != OutcomePartial || got.Failed != 1 || got.Installed != 1 || !strings.Contains(out, "cannot be read in full") {
				t.Errorf("drive = %+v, want the agent not installed and the command installed\n%s", got, out)
			}
			gone(t, h+"/.claude/agents/new.md")
		})
	}
}

// A panic in the walk is said, recorded as a refused drive, and does not leave Run.
func TestRunTurnsAPanicIntoARefusal(t *testing.T) {
	reset(t)
	h := newHome(t)
	d := filepath.Join(h, "drive")
	put(t, d+"/.claude/skills/s/SKILL.md", "s")
	looked = func(string) { panic("boom") }
	var out syncBuf
	Run(Options{Home: h, Drives: d, Out: &out})
	if !strings.Contains(out.String(), "internal error stopped it: boom") {
		t.Errorf("output = %q", out.String())
	}
	var st State
	if err := json.Unmarshal([]byte(body(t, h+"/.wardyn/"+StateFile)), &st); err != nil {
		t.Fatal(err)
	}
	if got := onlyDrive(t, st); got.Path != d || got.Outcome != OutcomeRefused || got.Reason != ReasonUnreadable {
		t.Errorf("drive = %+v, want refused %s", got, ReasonUnreadable)
	}
	gone(t, h+"/.claude")
	if ents, _ := os.ReadDir(h + "/.wardyn"); len(ents) != 1 {
		t.Errorf("~/.wardyn holds %v, want only the state file", ents)
	}
}

// A panic after the first install records the drive as partial with what it installed, not as refused with none.
func TestRunPanicAfterAnInstallIsPartial(t *testing.T) {
	reset(t)
	h := newHome(t)
	d := filepath.Join(h, "drive")
	put(t, d+"/.claude/skills/a/SKILL.md", "a")
	put(t, d+"/.claude/skills/b/SKILL.md", "b")
	calls := 0
	publish = func(string) error {
		if calls++; calls == 2 {
			panic("boom")
		}
		return nil
	}
	var out syncBuf
	Run(Options{Home: h, Drives: d + "," + h + "/drives/other", Out: &out, Run: "run-1"})
	var st State
	if err := json.Unmarshal([]byte(body(t, h+"/.wardyn/"+StateFile)), &st); err != nil {
		t.Fatal(err)
	}
	if len(st.Drives) != 2 || st.Run != "run-1" || st.V != StateVersion {
		t.Fatalf("state = %+v, want both drives of run-1\n%s", st, out.String())
	}
	if got := st.Drives[0]; got.Path != d || got.Outcome != OutcomePartial || got.Installed != 1 {
		t.Errorf("drive = %+v, want partial with 1 installed", got)
	}
	if got := st.Drives[1]; got.Outcome != OutcomeRefused || got.Reason != ReasonUnreadable || got.Installed != 0 {
		t.Errorf("drive not reached = %+v, want refused", got)
	}
	if body(t, h+"/.claude/skills/a/SKILL.md") != "a" {
		t.Error("the entry installed before the panic is gone")
	}
}

// An earlier start's state file is removed, following no link, before anything is read, and the new one names
// this run.
func TestLayerRemovesAnEarlierStateFileFirst(t *testing.T) {
	reset(t)
	h := newHome(t)
	d := filepath.Join(h, "drive")
	put(t, d+"/.claude/skills/s/SKILL.md", "s")
	outside := filepath.Join(t.TempDir(), "outside.json")
	put(t, outside, `{"v":2,"run":"run-0","drives":[]}`)
	if err := os.MkdirAll(h+"/.wardyn", 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, h+"/.wardyn/"+StateFile); err != nil {
		t.Fatal(err)
	}
	present := true
	looked = func(string) {
		_, err := os.Lstat(h + "/.wardyn/" + StateFile)
		present = present && err == nil
	}
	st, out := run(t, Options{Home: h, Drives: d, Run: "run-1"})
	if present || onlyDrive(t, st).Installed != 1 {
		t.Fatalf("state file present while the drive was read: %v; drive = %+v\n%s", present, st.Drives, out)
	}
	if body(t, outside) != `{"v":2,"run":"run-0","drives":[]}` {
		t.Error("the link's target changed")
	}
	var saved State
	if err := json.Unmarshal([]byte(body(t, h+"/.wardyn/"+StateFile)), &saved); err != nil || saved.Run != "run-1" {
		t.Errorf("state file = %+v, %v, want run-1's", saved, err)
	}
}

func manyKeys(n int) string {
	var b strings.Builder
	for i := range n {
		fmt.Fprintf(&b, "k%d: 1\n", i)
	}
	return b.String()
}

// Reading a name costs memory in proportion to the bound, whatever the keys: a closed block of repeated or
// distinct keys at the strict bound, which is decoded and has more keys than maxKeys, and the same at the
// in-place bound, where a block past frontMatterMax is scanned, not decoded.
func TestFrontNamesCostIsBounded(t *testing.T) {
	fill := func(unit func(i int) string, size int) string {
		var b strings.Builder
		b.WriteString("---\n")
		for i := 0; b.Len() < size-32; i++ {
			b.WriteString(unit(i))
		}
		b.WriteString("---\n")
		return b.String()
	}
	repeated := func(int) string { return "a: 1\n" }
	names := func(int) string { return "name: x\n" }
	distinct := func(i int) string { return fmt.Sprintf("k%d: 1\n", i) }
	dir := t.TempDir()
	at, err := unix.Open(dir, dirFlags, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer unix.Close(at)
	for _, c := range []struct {
		label  string
		unit   func(int) string
		size   int
		strict bool
		max    uint64
	}{
		{"repeated keys, strict", repeated, frontMatterMax, true, 16 << 20},
		{"repeated name keys, strict", names, frontMatterMax, true, 16 << 20},
		{"distinct keys, strict", distinct, frontMatterMax, true, 16 << 20},
		{"repeated keys, in place", repeated, inPlaceFrontMax, false, 48 << 20},
		{"repeated name keys, in place", names, inPlaceFrontMax, false, 48 << 20},
		{"distinct keys, in place", distinct, inPlaceFrontMax, false, 48 << 20},
	} {
		t.Run(c.label, func(t *testing.T) {
			put(t, dir+"/f.md", fill(c.unit, c.size))
			var m0, m1 runtime.MemStats
			runtime.GC()
			runtime.ReadMemStats(&m0)
			start := time.Now()
			got, unreadable := frontNames(at, "f.md", c.strict)
			took := time.Since(start)
			runtime.ReadMemStats(&m1)
			alloc := m1.TotalAlloc - m0.TotalAlloc
			t.Logf("names=%d unreadable=%v alloc=%dKiB took=%s", len(got), unreadable, alloc>>10, took)
			if alloc > c.max {
				t.Errorf("allocated %d bytes, want at most %d", alloc, c.max)
			}
			if c.strict != unreadable {
				t.Errorf("unreadable = %v, want %v (more keys than the bound)", unreadable, c.strict)
			}
		})
	}
}
