// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package foldersync

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestSyncDenied(t *testing.T) {
	for _, rel := range []string{
		".git", ".git/hooks/pre-commit", "a/.git/config", ".GIT/config", ".envrc", "pkg/.envrc", ".ENVRC", ".direnv/x", "a/.direnv",
		".vscode/tasks.json", ".vscode/launch.json", "a/.vscode/tasks.json", ".VSCode/Tasks.json",
		".idea/runConfigurations/x.xml", ".idea/runConfigurations", ".idea/workspace.xml", "a/.idea/workspace.xml",
	} {
		if !syncDenied(rel) {
			t.Errorf("%q is not denied", rel)
		}
	}
	for _, rel := range []string{
		"", "main.go", ".gitignore", ".github/workflows/ci.yml", ".gitattributes", "envrc", "a.envrc", ".vscode/settings.json",
		".vscode", ".idea/misc.xml", ".idea", "src/.vscode-test/x", "git/config",
	} {
		if syncDenied(rel) {
			t.Errorf("%q is denied", rel)
		}
	}
}

func TestSyncShortName(t *testing.T) {
	for name, want := range map[string]bool{
		"GIT~1": true, "git~1": true, "VSCODE~1": true, "ENVRC~12": true, "GI1A2B~1": true, "TASKS~1.JSO": true, "A~1.B": true, "GIT~1.": true, "GIT~1 ": true,
		"": false, ".git": false, "main.go": false, "main.go~": false, "~1": false, "a~b": false, "backup~2024": false, "LONGNAME~1": false, "a~1.json": false,
	} {
		if got := syncShortName(name); got != want {
			t.Errorf("syncShortName(%q) = %v, want %v", name, got, want)
		}
	}
	dir := t.TempDir()
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	if err := os.WriteFile(filepath.Join(dir, "GIT~1"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if !syncListedAs(root, "GIT~1") || syncListedAs(root, "GIT~2") || syncListedAs(root, "none/GIT~1") {
		t.Error("syncListedAs does not follow the directory's own names")
	}
}

func TestSyncRemoteDir(t *testing.T) {
	for in, want := range map[string]string{
		"":                       "/home/agent/work",
		"/home/agent/work/proj/": "/home/agent/work/proj",
		"/home/agent//x/./y":     "/home/agent/x/y",
	} {
		if got, err := RemoteDir(in); err != nil || got != want {
			t.Errorf("RemoteDir(%q) = %q, %v; want %q", in, got, err, want)
		}
	}
	for _, in := range []string{
		"work", "./work", "/", "/etc", "/home/agent", "/home/agent/", "/home/agentx/w", "/home/agent/../etc",
		"/home/agent/work/..", "/home/agent/%d", "/home/agent/a\nb", "/home/agent/a\x7f", "/home/agent/\xff",
	} {
		if got, err := RemoteDir(in); err == nil {
			t.Errorf("RemoteDir(%q) = %q, want refused", in, got)
		}
	}
}

func TestSyncEntryName(t *testing.T) {
	for _, n := range []string{"a", "a b", ".hidden", "..x", "x.."} {
		if err := syncEntryName(n); err != nil {
			t.Errorf("%q refused: %v", n, err)
		}
	}
	for _, n := range []string{"", ".", "..", "a/b", `a\b`, "a\x00b", "\xff"} {
		if err := syncEntryName(n); err == nil {
			t.Errorf("%q accepted", n)
		}
	}
}

func TestSyncCollisions(t *testing.T) {
	got := syncCollisions([]string{"a/B.txt", "a/b.TXT", "c/d", "c/d", "e", "E", "E/x"})
	for _, p := range []string{"a/B.txt", "a/b.TXT", "e", "E"} {
		if !got[p] {
			t.Errorf("%q not flagged: %v", p, got)
		}
	}
	if !syncCollides(got, "E/x") {
		t.Error("a file under a colliding directory is not refused")
	}
	if got["c/d"] || len(got) != 4 || syncCollides(got, "c/d") {
		t.Errorf("one path listed twice is not a collision: %v", got)
	}
}

func TestSyncCheckLocal(t *testing.T) {
	dir := t.TempDir()
	outside := t.TempDir()
	_ = os.Symlink(outside, filepath.Join(dir, "link"))
	_ = os.MkdirAll(filepath.Join(dir, "real"), 0o755)
	_ = os.Symlink(outside, filepath.Join(dir, "real", "inner"))
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()

	for _, rel := range []string{"a.txt", "real/x", "new/deep/x"} {
		if err := syncCheckLocal(root, rel); err != nil {
			t.Errorf("%q refused: %v", rel, err)
		}
	}
	for _, rel := range []string{"", "..", "../x", "a/../../x", "/etc/passwd", "a//b", "./a", "a/./b", "link", "link/x", "real/inner/x", "a/..\x00"} {
		if err := syncCheckLocal(root, rel); err == nil {
			t.Errorf("%q accepted", rel)
		}
	}
}

func TestSyncStateStaysOutsideTheTree(t *testing.T) {
	root := t.TempDir()
	if err := StateOutside(root, filepath.Join(root, "x", "state.json")); err == nil {
		t.Error("a state file inside the synced directory was accepted")
	}
	if err := StateOutside(root, filepath.Join(filepath.Dir(root), "elsewhere", "state.json")); err != nil {
		t.Errorf("a state file outside refused: %v", err)
	}
	t.Setenv("HOME", root)
	p, err := StatePath("run-1", "/l", "/r")
	if err != nil || !strings.Contains(filepath.ToSlash(p), ".local/state/wardyn/sync/run-1-") {
		t.Errorf("state path = %q, %v", p, err)
	}
	if err := StateOutside(root, p); err == nil {
		t.Error("syncing $HOME would put the state file in the tree")
	}
}

func TestSyncStateRoundTripAndPairing(t *testing.T) {
	file := filepath.Join(t.TempDir(), "s", "state.json")
	st, err := LoadState(file, "/l", "/home/agent/r")
	if err != nil || len(st.Files) != 0 {
		t.Fatalf("fresh state: %v %+v", err, st)
	}
	st.Files["a"] = FileSeen{Local: Side{1, 2}, Remote: Side{3, 4}}
	if err := st.SaveUnder(file, filepath.Dir(filepath.Dir(file))); err != nil {
		t.Fatal(err)
	}
	if fi, _ := os.Stat(file); fi.Mode().Perm() != 0o600 {
		t.Errorf("state mode = %v", fi.Mode())
	}
	back, _ := LoadState(file, "/l", "/home/agent/r")
	if !slices.Equal(keysOf(back.Files), []string{"a"}) {
		t.Errorf("state not restored: %+v", back)
	}
	other, _ := LoadState(file, "/l2", "/home/agent/r")
	if len(other.Files) != 0 {
		t.Error("state for another directory pairing was reused")
	}
	_ = os.WriteFile(file, []byte("{"), 0o600)
	if _, err := LoadState(file, "/l", "/home/agent/r"); err == nil {
		t.Error("a corrupt state file was silently ignored")
	}
}

func keysOf[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	slices.Sort(out)
	return out
}
