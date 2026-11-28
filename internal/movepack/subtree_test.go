// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package movepack_test

import (
	"bytes"
	"errors"
	"strings"
	"testing"

	"github.com/cjohnstoniv/wardyn/internal/movepack"
)

const harnessDir = "/home/agent/work/.wardyn/harness"

var harnessSet = movepack.Set{Roots: []string{"/home/agent/work"}, Exclude: []string{
	movepack.SubtreeName(harnessDir, ".credentials.json"), movepack.SubtreeName(harnessDir, "auth.json"), movepack.LinksIn(harnessDir),
}}

// TestMoveSet_SubtreeNameAndLinksIn: a login name beneath the harness directory is left out at any depth, the
// harness directory itself included, and the same name elsewhere is carried; a symlink directly in the harness
// directory is left out, and every other symlink and every transcript directory is carried.
func TestMoveSet_SubtreeNameAndLinksIn(t *testing.T) {
	h := strings.TrimPrefix(harnessDir, "/")
	deep := h + strings.Repeat("/d", 12)
	for _, c := range []struct {
		p    string
		typ  movepack.Type
		want bool
	}{
		{h + "/.credentials.json", movepack.TypeFile, true},
		{h + "/auth.json", movepack.TypeFile, true},
		{h + "/run-1/claude/.credentials.json", movepack.TypeFile, true},
		{deep + "/auth.json", movepack.TypeFile, true},
		{deep + "/.credentials.json/inner", movepack.TypeFile, true},
		{h + "/run-1/claude/projects/p/c.jsonl", movepack.TypeFile, false},
		{h + "/run-1", movepack.TypeDir, false},
		{"home/agent/work/app/auth.json", movepack.TypeFile, false},
		{"home/agent/work/.credentials.json", movepack.TypeFile, false},
		{"home/agent/work/.wardyn/harness-other/auth.json", movepack.TypeFile, false},
		{h + "/run-1", movepack.TypeSymlink, true},
		{h + "/run-1/claude", movepack.TypeSymlink, false},
		{"home/agent/work/app/link", movepack.TypeSymlink, false},
	} {
		if got := movepack.ExcludedEntry(c.p, c.typ, harnessSet.Exclude); got != c.want {
			t.Errorf("ExcludedEntry(%s, %s) = %v; want %v", c.p, c.typ, got, c.want)
		}
	}
	if movepack.Excluded(h+"/run-1", harnessSet.Exclude) {
		t.Error("the path-only check left out a harness child by the link rule")
	}
}

// TestMoveSet_HarnessFiltersAtPackAndUnpack: the writer refuses a login-named file beneath the harness directory
// and drops a symlink directly in it; the reader refuses either in a crafted stream and reads the transcripts.
func TestMoveSet_HarnessFiltersAtPackAndUnpack(t *testing.T) {
	const w = "home/agent/work"
	h := strings.TrimPrefix(harnessDir, "/")
	var buf bytes.Buffer
	wr, err := movepack.NewWriter(&buf, harnessSet)
	if err != nil {
		t.Fatal(err)
	}
	add := func(f file) error { return wr.Add(f.h, strings.NewReader(f.content)) }
	for _, f := range []file{dir(w), dir(w + "/.wardyn"), dir(h), dir(h + "/run-1")} {
		if err := add(f); err != nil {
			t.Fatalf("add %s: %v", f.h.Path, err)
		}
	}
	if err := add(reg(h+"/run-1/auth.json", "synthetic")); !errors.Is(err, movepack.ErrArchiveRefused) || !strings.Contains(err.Error(), "left out") {
		t.Fatalf("add a login-named file = %v; want it refused as left out", err)
	}
	for _, f := range []file{reg(h+"/run-1/c.jsonl", "{}\n"), link(h+"/run-9", "/home/agent/.claude"), link(w+"/.wardyn/x", "harness")} {
		if err := add(f); err != nil {
			t.Fatalf("add %s: %v", f.h.Path, err)
		}
	}
	m, err := wr.Close()
	if err != nil {
		t.Fatal(err)
	}
	if m.Entries != 6 || strings.Contains(buf.String(), "run-9") {
		t.Fatalf("stream holds %d entries (run-9 present %v); want 6, the harness-child link dropped and the other kept", m.Entries, strings.Contains(buf.String(), "run-9"))
	}
	if _, err := readAll(bytes.NewReader(buf.Bytes()), movepack.Options{Set: harnessSet}); err != nil {
		t.Fatalf("read the packed stream: %v", err)
	}

	deep := h + strings.Repeat("/d", 12)
	dirs := []rawEntry{{h: dirH(w)}, {h: dirH(w + "/.wardyn")}, {h: dirH(h)}}
	for q := h + "/d"; len(q) <= len(deep); q += "/d" {
		dirs = append(dirs, rawEntry{h: dirH(q)})
	}
	symH := regH(h + "/run-9")
	symH.Typeflag, symH.Linkname = '2', "/home/agent/.codex"
	for name, entries := range map[string][]rawEntry{
		"a deep login-named file":      append(append([]rawEntry(nil), dirs...), rawEntry{h: regH(deep + "/auth.json"), content: "synthetic"}),
		"a login file at the harness":  {{h: dirH(w)}, {h: dirH(w + "/.wardyn")}, {h: dirH(h)}, {h: regH(h + "/.credentials.json"), content: "synthetic"}},
		"a symlink in the harness dir": {{h: dirH(w)}, {h: dirH(w + "/.wardyn")}, {h: dirH(h)}, {h: symH}},
	} {
		if _, err := readAll(bytes.NewReader(raw(t, nil, entries...)), movepack.Options{Set: harnessSet}); !errors.Is(err, movepack.ErrArchiveRefused) || !strings.Contains(err.Error(), "leaves out") {
			t.Errorf("%s at unpack = %v; want it refused as left out", name, err)
		}
	}
}

// TestMoveSet_RefusesMalformedSubtreeRules: a subtree name or link rule that names no clean absolute directory, or
// a name that is empty, holds a separator or does not parse, is refused.
func TestMoveSet_RefusesMalformedSubtreeRules(t *testing.T) {
	for _, pat := range []string{"symlink:relative/dir", "symlink:/", "symlink:/a/../b", "/a/**/", "/a/**/b/c", "/a/**/[", "/a/./b/**/n"} {
		bad := movepack.Set{Roots: harnessSet.Roots, Exclude: []string{pat}}
		if _, err := movepack.NewWriter(&bytes.Buffer{}, bad); !errors.Is(err, movepack.ErrArchiveRefused) {
			t.Errorf("writer with exclude %q = %v; want ErrArchiveRefused", pat, err)
		}
	}
	if _, err := movepack.NewWriter(&bytes.Buffer{}, harnessSet); err != nil {
		t.Fatalf("the harness set = %v; want nil", err)
	}
}
