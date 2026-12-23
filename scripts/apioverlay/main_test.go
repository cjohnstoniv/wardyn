// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"encoding/json"
	"go/format"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

const header = "package x\n\nimport \"testing\"\n\n"

// fixture writes a module (package x) holding the given files and returns its directory.
func fixture(t *testing.T, files map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	files["go.mod"] = "module fixture\n\ngo 1.20\n"
	files["x.go"] = "package x\n"
	for name, body := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func tool(t *testing.T, args ...string) (int, string, string) {
	t.Helper()
	var out, errb bytes.Buffer
	code := run(args, &out, &errb)
	return code, out.String(), errb.String()
}

func keep(t *testing.T, dir, r string) (int, string, string) {
	t.Helper()
	return tool(t, "-dir", dir, "-keep", r, "-out", filepath.Join(dir, "out"))
}

func readLines(t *testing.T, path string) []string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return strings.Fields(string(b))
}

func exists(path string) bool { _, err := os.Stat(path); return err == nil }

func mustKeep(t *testing.T, dir, r string) string {
	t.Helper()
	if code, _, errs := keep(t, dir, r); code != 0 {
		t.Fatalf("-keep %q: exit %d: %s", r, code, errs)
	}
	return filepath.Join(dir, "out")
}

func TestListIsSorted(t *testing.T) {
	dir := fixture(t, map[string]string{
		"b_test.go": header + "func TestB(t *testing.T) {}\nfunc BenchmarkB(b *testing.B) {}\n",
		"a_test.go": header + "func TestA(t *testing.T) {}\n",
	})
	code, out, _ := tool(t, "-dir", dir, "-list")
	if code != 0 || out != "BenchmarkB\nTestA\nTestB\n" {
		t.Fatalf("exit %d, list %q", code, out)
	}
}

func TestBlankKeepsLinesAndRewritesImports(t *testing.T) {
	src := "package x\n\nimport (\n\t\"strings\"\n\ttt \"testing\"\n\t\"os\"\n)\n\n// TestUses uses strings.\n//\n// A second doc line.\nfunc TestUses(t *tt.T) {\n\t_ = strings.ToUpper(\"a\")\n}\n\nfunc TestKept(t *tt.T) { _ = os.Args }\n"
	dir := fixture(t, map[string]string{"a_test.go": src})
	out := mustKeep(t, dir, "^TestKept$")
	got, err := os.ReadFile(filepath.Join(out, "src", "a_test.go"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Count(string(got), "\n") != strings.Count(src, "\n") {
		t.Fatalf("line count changed:\n%s", got)
	}
	if strings.Contains(string(got), "TestUses") || strings.Contains(string(got), "A second doc line") {
		t.Fatalf("TestUses or its doc comment survived:\n%s", got)
	}
	if !strings.Contains(string(got), "_ \"strings\"") || !strings.Contains(string(got), "tt \"testing\"") || !strings.Contains(string(got), "\"os\"") {
		t.Fatalf("imports not rewritten as expected (strings blank, tt and os kept):\n%s", got)
	}
	if _, err := format.Source(got); err != nil {
		t.Fatalf("the blanked file does not parse: %v", err)
	}
	if kept := readLines(t, filepath.Join(out, "kept.list")); !slices.Equal(kept, []string{"TestKept"}) {
		t.Fatalf("kept.list %v", kept)
	}
	var ov struct{ Replace map[string]string }
	b, _ := os.ReadFile(filepath.Join(out, "overlay.json"))
	if err := json.Unmarshal(b, &ov); err != nil || len(ov.Replace) != 1 {
		t.Fatalf("overlay.json %s: %v", b, err)
	}
	if ov.Replace[filepath.Join(dir, "a_test.go")] != filepath.Join(out, "src", "a_test.go") {
		t.Fatalf("overlay.json maps %v", ov.Replace)
	}
}

func TestMainShapes(t *testing.T) {
	dir := fixture(t, map[string]string{
		"a_test.go": header + "func TestMain(m *testing.M) { m.Run() }\nfunc TestOther(t *testing.T) {}\n",
		"b_test.go": header + "func TestKeep(t *testing.T) {}\n",
	})
	if code, out, _ := tool(t, "-dir", dir, "-list"); code != 0 || out != "TestKeep\nTestOther\n" {
		t.Fatalf("TestMain(*testing.M) must not be listed: exit %d, %q", code, out)
	}
	out := mustKeep(t, dir, "^TestKeep$")
	b, _ := os.ReadFile(filepath.Join(out, "src", "a_test.go"))
	if !strings.Contains(string(b), "func TestMain(m *testing.M)") || strings.Contains(string(b), "TestOther") {
		t.Fatalf("TestMain stays, TestOther goes:\n%s", b)
	}
	dir = fixture(t, map[string]string{"a_test.go": header + "func TestMain(t *testing.T) {}\nfunc TestKeep(t *testing.T) {}\n"})
	if code, out, _ := tool(t, "-dir", dir, "-list"); code != 0 || out != "TestKeep\nTestMain\n" {
		t.Fatalf("TestMain(*testing.T) is an ordinary test: exit %d, %q", code, out)
	}
	out = mustKeep(t, dir, "^TestKeep$")
	b, _ = os.ReadFile(filepath.Join(out, "src", "a_test.go"))
	if strings.Contains(string(b), "TestMain") {
		t.Fatalf("TestMain(*testing.T) should be blanked:\n%s", b)
	}
}

func TestATestNamedElsewhereIsKept(t *testing.T) {
	dir := fixture(t, map[string]string{
		"a_test.go": header + "func TestHelperLike(t *testing.T) {}\nfunc TestOther(t *testing.T) {}\n",
		"b_test.go": header + "func TestSelected(t *testing.T) { TestHelperLike(t) }\n",
	})
	out := mustKeep(t, dir, "^TestSelected$")
	if kept := readLines(t, filepath.Join(out, "kept.list")); !slices.Equal(kept, []string{"TestHelperLike", "TestSelected"}) {
		t.Fatalf("kept.list %v", kept)
	}
	if exp := readLines(t, filepath.Join(out, "expected.list")); !slices.Equal(exp, []string{"TestSelected"}) {
		t.Fatalf("expected.list %v", exp)
	}
}

func TestSelectorsGoRewritesBlankNothing(t *testing.T) {
	dir := fixture(t, map[string]string{"a_test.go": header + "func TestA_B(t *testing.T) {}\nfunc TestC(t *testing.T) {}\nfunc TestD(t *testing.T) {}\n"})
	for _, r := range []string{"A/B", "(?i)testc", "TestA B", "TestA\tB", "TestA\u0001", "Test[A]", `TestA\_B`, "TestC{1}"} {
		out := mustKeep(t, dir, r)
		if got := readLines(t, filepath.Join(out, "kept.list")); len(got) != 3 {
			t.Errorf("%q: kept.list %v, want every test", r, got)
		}
		if b, _ := os.ReadFile(filepath.Join(out, "full-source")); string(b) != r {
			t.Errorf("%q: full-source holds %q", r, b)
		}
		if b, _ := os.ReadFile(filepath.Join(out, "overlay.json")); strings.TrimSpace(string(b)) != `{"Replace":{}}` {
			t.Errorf("%q: overlay.json %s", r, b)
		}
		if exists(filepath.Join(out, "expected.list")) {
			t.Errorf("%q: an unprojected build wrote expected.list", r)
		}
	}
}

func TestGoRunsWhatTheFallbackCompiles(t *testing.T) {
	dir := fixture(t, map[string]string{"a_test.go": header + "func TestA_B(t *testing.T) {}\nfunc TestC(t *testing.T) {}\nfunc TestD(t *testing.T) {}\n"})
	const r = "^TestA B$|^TestC$"
	out := mustKeep(t, dir, r)
	if got := readLines(t, filepath.Join(out, "kept.list")); len(got) != 3 || exists(filepath.Join(out, "expected.list")) {
		t.Fatalf("the fallback keeps every test and writes no expected.list: %v", got)
	}
	cmd := exec.Command("go", "test", "-count=1", "-v", "-run", r, "./...")
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GOFLAGS=")
	b, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("go test: %v\n%s", err, b)
	}
	s := string(b)
	if !strings.Contains(s, "--- PASS: TestA_B") || !strings.Contains(s, "--- PASS: TestC ") || strings.Contains(s, "TestD") {
		t.Fatalf("go test -run %q should run TestA_B and TestC only:\n%s", r, s)
	}
}

func TestAlternationSelectsTheSameNames(t *testing.T) {
	dir := fixture(t, map[string]string{"a_test.go": header + "func TestA(t *testing.T) {}\nfunc TestB(t *testing.T) {}\nfunc TestAB(t *testing.T) {}\n"})
	flat := readLines(t, filepath.Join(mustKeep(t, dir, "^TestA$|^TestB$"), "expected.list"))
	grouped := readLines(t, filepath.Join(mustKeep(t, dir, "^(TestA|TestB)$"), "expected.list"))
	if !slices.Equal(flat, grouped) || !slices.Equal(flat, []string{"TestA", "TestB"}) {
		t.Fatalf("flat %v, grouped %v", flat, grouped)
	}
}

func TestUnsupportedInputFailsClosed(t *testing.T) {
	good := header + "func TestA(t *testing.T) {}\nfunc TestB(t *testing.T) {}\n"
	cases := map[string]map[string]string{
		"fuzz":        {"a_test.go": good + "func FuzzX(f *testing.F) {}\n"},
		"example":     {"a_test.go": good + "func ExampleX() {}\n"},
		"directive":   {"a_test.go": good + "//go:noinline\nfunc helper() {}\n"},
		"wrong shape": {"a_test.go": good + "func TestC(t *testing.T, x int) {}\n"},
		"generic":     {"a_test.go": good + "func TestC[T any](t *testing.T) {}\n"},
		"xtest":       {"a_test.go": good, "b_test.go": "package x_test\n\nimport \"testing\"\n\nfunc TestX(t *testing.T) {}\n"},
		"dot import":  {"a_test.go": "package x\n\nimport (\n\t. \"strings\"\n\t\"testing\"\n)\n\nfunc TestA(t *testing.T) { _ = ToUpper(\"a\") }\nfunc TestB(t *testing.T) {}\n"},
		"duplicate":   {"a_test.go": good, "b_test.go": header + "func TestA(t *testing.T) {}\n"},
	}
	for name, files := range cases {
		dir := fixture(t, files)
		if code, _, errs := keep(t, dir, "^TestA$"); code != 1 {
			t.Errorf("%s: -keep exit %d, want 1 (%s)", name, code, errs)
		}
	}
	dir := fixture(t, map[string]string{"a_test.go": "package x\n"})
	if code, _, _ := tool(t, "-dir", dir, "-list"); code != 1 {
		t.Errorf("no tests: -list exit %d, want 1", code)
	}
	dir = fixture(t, map[string]string{"a_test.go": good})
	for _, r := range []string{"^TestNone$", "^(TestA"} {
		if code, _, _ := keep(t, dir, r); code != 1 {
			t.Errorf("selector %q: exit %d, want 1", r, code)
		}
	}
	if code, _, _ := tool(t, "-dir", dir); code != 2 {
		t.Errorf("no mode: exit %d, want 2", code)
	}
}

func TestADirectiveOnlyBlocksAFileWithABlankedTest(t *testing.T) {
	dir := fixture(t, map[string]string{
		"a_test.go": header + "func TestA(t *testing.T) {}\n",
		"b_test.go": header + "//go:noinline\nfunc helper() {}\n\nfunc TestB(t *testing.T) {}\n",
	})
	if code, _, _ := keep(t, dir, "^(TestA|TestB)$"); code != 0 {
		t.Fatalf("a file nothing is blanked from needs no directive check: exit %d", code)
	}
}

func TestStaleMarkersAreRemoved(t *testing.T) {
	dir := fixture(t, map[string]string{"a_test.go": header + "func TestA(t *testing.T) {}\nfunc TestB(t *testing.T) {}\n"})
	out := mustKeep(t, dir, "Test A")
	mustKeep(t, dir, "^TestA$")
	if exists(filepath.Join(out, "full-source")) {
		t.Fatal("a stale full-source marker survived a projected run")
	}
	mustKeep(t, dir, "Test A")
	if exists(filepath.Join(out, "expected.list")) {
		t.Fatal("a stale expected.list survived an unprojected run")
	}
}

func TestImportsSharedByFilesAreResolvedOnce(t *testing.T) {
	file := "package x\n\nimport (\n\t\"strings\"\n\t\"testing\"\n)\n\nfunc Test%s(t *testing.T) { _ = strings.ToUpper(\"a\") }\n"
	dir := fixture(t, map[string]string{"a_test.go": strings.Replace(file, "%s", "A", 1), "b_test.go": strings.Replace(file, "%s", "B", 1), "c_test.go": header + "func TestC(t *testing.T) {}\n"})
	out := mustKeep(t, dir, "^TestC$")
	for _, f := range []string{"a_test.go", "b_test.go"} {
		b, err := os.ReadFile(filepath.Join(out, "src", f))
		if err != nil || !strings.Contains(string(b), "_ \"strings\"") {
			t.Fatalf("%s: %v\n%s", f, err, b)
		}
	}
}

func TestPackageNamesReportsGoListStderr(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "go.mod"), []byte("garbage\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	p := &pkg{dir: dir}
	_, err := p.packageNames([]string{"example.com/x"}, "")
	if err == nil || !strings.Contains(err.Error(), "unknown directive") {
		t.Fatalf("want go list's own message in the error, got %v", err)
	}
}
