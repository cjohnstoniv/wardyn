// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// funcWith builds a function whose complexity is exactly n (1 + n-1 ifs).
func funcWith(name string, n int, prefix string) string {
	var b strings.Builder
	b.WriteString(prefix + "func " + name + "(x int) int {\n")
	for i := 1; i < n; i++ {
		fmt.Fprintf(&b, "\tif x == %d {\n\t\treturn %d\n\t}\n", i, i)
	}
	b.WriteString("\treturn 0\n}\n")
	return b.String()
}

func TestScanLimit(t *testing.T) {
	src := "package p\n" + funcWith("atLimit", 30, "") + funcWith("overLimit", 31, "")
	got, err := scan("f.go", []byte(src), nil, 30)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].name != "overLimit" || got[0].score != 31 {
		t.Fatalf("want only overLimit at 31, got %+v", got)
	}
}

func TestComplexityCountsLikeGocyclo(t *testing.T) {
	src := `package p
func f(a, b int, c chan int) {
	for i := 0; i < a; i++ { // for +1
		if a > 0 && b > 0 || a < b { // if +1, && +1, || +1
		}
	}
	for range c { // range +1
	}
	switch a { // case +1; default does not count
	case 1:
	default:
	}
	select { // comm +1; default does not count
	case <-c:
	default:
	}
	_ = func() { if a > 0 {} } // literal's if +1
}
`
	got, err := scan("f.go", []byte(src), nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].score != 9 {
		t.Fatalf("want complexity 9, got %+v", got)
	}
}

func TestScanOnlyTouchedFunctions(t *testing.T) {
	src := "package p\n" + funcWith("first", 31, "") + funcWith("second", 31, "")
	// "first" spans lines 2..(2+3*30+2); touch only a line inside "second".
	second := 2 + 3*30 + 3
	got, err := scan("f.go", []byte(src), []span{{from: second + 1, to: second + 1}}, 30)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].name != "second" {
		t.Fatalf("want only second, got %+v", got)
	}
}

func TestNolintGocycloSkips(t *testing.T) {
	src := "package p\n" + funcWith("big", 40, "//nolint:gocyclo // linear\n")
	got, err := scan("f.go", []byte(src), nil, 30)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 0 {
		t.Fatalf("nolint function reported: %+v", got)
	}
}

func TestLimitFrom(t *testing.T) {
	yml := "    gocyclo:\n      min-complexity: 30\n    gocognit:\n      min-complexity: 60\n"
	if n, err := limitFrom(yml); err != nil || n != 30 {
		t.Fatalf("got %d, %v", n, err)
	}
}

func TestParseDiff(t *testing.T) {
	d := "+++ b/a.go\n@@ -1,2 +10,3 @@ x\n@@ -9 +20 @@\n@@ -30,2 +40,0 @@\n+++ b/b.txt\n@@ -1 +1 @@\n"
	got := parseDiff(d)
	if len(got) != 1 || len(got["a.go"]) != 3 || got["a.go"][0] != (span{from: 10, to: 12}) || got["a.go"][1] != (span{from: 20, to: 20}) {
		t.Fatalf("got %+v", got)
	}
}

func TestNolintDirectiveParsing(t *testing.T) {
	// internal/api/runs_dispatch.go's pattern: funlen only, gocyclo only in the explanation.
	prose := "//nolint:funlen // linear dispatch, passes gocyclo/gocognit"
	real := "//nolint:funlen,gocyclo // long and branchy"
	for text, want := range map[string]bool{
		prose:              false,
		real:               true,
		"//nolint:gocyclo": true,
		"//nolint:funlen, gocyclo // long and branchy": true,
		"//nolint:funlen, GoCyclo":                     true,
		"//nolint:funlen, gocognit // not this one":    false,
		"// nolint:all":                                true,
		"//nolint":                                     true,
		"//nolint:funlen":                              false,
		"// about nolint:gocyclo":                      false,
		"//\tnolint:gocyclo":                           false, // v2.15.0 trims slashes and spaces only
		"// \tnolint:gocyclo":                          false,
		"//nolint\tgocyclo":                            false, // the delimiter is a space, a colon or the end
		"///nolint:gocyclo":                            true,  // an extra slash is trimmed
		"//  nolint:gocyclo":                           true,
		"//nolint:allfoo":                              true, // the "nolint:all" prefix covers everything
		"//nolint:funlen,all":                          true,
	} {
		if got := nolintDirective(text); got != want {
			t.Errorf("%q: got %v want %v", text, got, want)
		}
	}
	src := "package p\n" + funcWith("a", 40, prose+"\n") + funcWith("b", 40, real+"\n")
	got, err := scan("f.go", []byte(src), nil, 30)
	if err != nil || len(got) != 1 || got[0].name != "a" {
		t.Fatalf("want only a reported, got %+v, %v", got, err)
	}
	trailing := "package p\nfunc c(x int) int { //nolint:gocyclo\n" + strings.Repeat("\tif x == 1 {\n\t}\n", 40) + "\treturn 0\n}\n"
	if got, _ := scan("f.go", []byte(trailing), nil, 30); len(got) != 0 {
		t.Fatalf("first-line directive ignored: %+v", got)
	}
}

func TestPackageScopeFuncLiteral(t *testing.T) {
	body := strings.Repeat("\t\tif x == 1 {\n\t\t}\n", 35)
	src := "package p\nvar big = func(x int) {\n" + body + "}\n"
	got, err := scan("f.go", []byte(src), nil, 30)
	if err != nil || len(got) != 1 || got[0].name != "big" || got[0].score != 36 {
		t.Fatalf("want big at 36, got %+v, %v", got, err)
	}
}

func TestTestFilesSkipped(t *testing.T) {
	src := "package p\n" + funcWith("big", 40, "")
	got, err := scan("f_test.go", []byte(src), nil, 30)
	if err != nil || len(got) != 0 {
		t.Fatalf("test file reported: %+v, %v", got, err)
	}
}

func TestDeletionOnlyHunk(t *testing.T) {
	// "big" spans lines 2..(2+3*39+2); a deletion between two lines inside it still counts.
	src := "package p\n" + funcWith("big", 40, "") + "\n" + funcWith("next", 40, "")
	inside := []span{{from: 10, to: 10, del: true}}
	if got, _ := scan("f.go", []byte(src), inside, 30); len(got) != 1 || got[0].name != "big" {
		t.Fatalf("interior deletion missed: %+v", got)
	}
	// A deleted neighbour leaves a plain deletion at the blank line above "next": not an edit of next.
	blank := 2 + 3*39 + 3 // the blank line between the functions
	if got, _ := scan("f.go", []byte(src), []span{{from: blank, to: blank, del: true}}, 30); len(got) != 0 {
		t.Fatalf("removed neighbour flagged an unrelated function: %+v", got)
	}
}

// diffFor builds `git diff -U0` text for one file from hunk headers and body lines.
func diffFor(file string, hunks ...string) string {
	return "diff --git a/" + file + " b/" + file + "\n--- a/" + file + "\n+++ b/" + file + "\n" + strings.Join(hunks, "")
}

func TestRemovedDirectiveExposesFunction(t *testing.T) {
	// Line 2 is blank, line 3 held the directive, the function follows: git -U0 reports "@@ -3 +2,0 @@".
	src := "package p\n\n" + funcWith("big", 40, "")
	d := diffFor("f.go", "@@ -3 +2,0 @@\n-//nolint:gocyclo\n")
	spans := parseDiff(d)["f.go"]
	if len(spans) != 1 || !spans[0].del || spans[0].from != 2 || !spans[0].directive {
		t.Fatalf("diff parsed as %+v", spans)
	}
	if got, _ := scan("f.go", []byte(src), spans, 30); len(got) != 1 || got[0].name != "big" {
		t.Fatalf("removed directive not caught: %+v", got)
	}
	// Deleting an ordinary line above the function, same shape, exposes nothing.
	plain := parseDiff(diffFor("f.go", "@@ -3 +2,0 @@\n-// old note\n"))["f.go"]
	if got, _ := scan("f.go", []byte(src), plain, 30); len(got) != 0 {
		t.Fatalf("plain deletion flagged: %+v", got)
	}
}

func TestSkipsGeneratedAndIgnoreDirective(t *testing.T) {
	gen := "// Code generated by tool. DO NOT EDIT.\n\npackage p\n" + funcWith("big", 40, "")
	if got, _ := scan("f.go", []byte(gen), nil, 30); len(got) != 0 {
		t.Fatalf("generated file reported: %+v", got)
	}
	// Lax mode: any marker in the comments before the package clause counts, in any case.
	lax := "// This file is auto-generated. do not edit.\n\npackage p\n" + funcWith("big", 40, "")
	if got, _ := scan("f.go", []byte(lax), nil, 30); len(got) != 0 {
		t.Fatalf("lax-marked generated file reported: %+v", got)
	}
	// A marker after the package clause (a template in a string, say) does not make the file generated.
	late := "package p\n" + funcWith("big", 40, "") + "const t = `\n// Code generated by x. DO NOT EDIT.\n`\n"
	if got, _ := scan("f.go", []byte(late), nil, 30); len(got) != 1 {
		t.Fatalf("a marker after the package clause hid a big function: %+v", got)
	}
	ign := "package p\n" + funcWith("big", 40, "//gocyclo:ignore\n")
	if got, _ := scan("f.go", []byte(ign), nil, 30); len(got) != 0 {
		t.Fatalf("//gocyclo:ignore not honoured: %+v", got)
	}
}

func TestHostedBuildMatch(t *testing.T) {
	dir := t.TempDir()
	cases := map[string]bool{
		"plain.go":     true,
		"w_windows.go": false,
		"d_linux.go":   true,
		"tagged.go":    true,  // //go:build docker
		"other.go":     false, // //go:build integration
		"notlinux.go":  false, // //go:build !linux
		"both.go":      true,  // //go:build docker && k8s
	}
	bodies := map[string]string{
		"tagged.go":   "//go:build docker\n\npackage p\n",
		"other.go":    "//go:build integration\n\npackage p\n",
		"notlinux.go": "//go:build !linux\n\npackage p\n",
		"both.go":     "//go:build docker && k8s\n\npackage p\n",
	}
	for name, want := range cases {
		body, ok := bodies[name]
		if !ok {
			body = "package p\n"
		}
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		if got, err := hostedBuild(p); err != nil || got != want {
			t.Errorf("%s: got %v want %v", name, got, want)
		}
	}
}

func TestEditedDocDirectiveTouchesFunction(t *testing.T) {
	// Line 2 is the directive, the over-limit function follows; an edit of line 2 is "@@ -2 +2 @@".
	hunk := diffFor("f.go", "@@ -2 +2 @@\n-//nolint:funlen,gocyclo\n+//nolint:funlen\n")
	src := "package p\n" + funcWith("big", 40, "//nolint:funlen\n")
	if got, _ := scan("f.go", []byte(src), parseDiff(hunk)["f.go"], 30); len(got) != 1 || got[0].name != "big" {
		t.Fatalf("narrowed directive not checked: %+v", got)
	}
	// The reverse edit keeps the function exempt.
	src = "package p\n" + funcWith("big", 40, "//nolint:funlen,gocyclo\n")
	hunk = diffFor("f.go", "@@ -2 +2 @@\n-//nolint:funlen\n+//nolint:funlen,gocyclo\n")
	if got, _ := scan("f.go", []byte(src), parseDiff(hunk)["f.go"], 30); len(got) != 0 {
		t.Fatalf("widened directive reported: %+v", got)
	}
}

func TestPreviousFunctionLastLineEditDoesNotTouchNext(t *testing.T) {
	src := "package p\n" + funcWith("prev", 3, "") + "\n" + funcWith("next", 40, "// next is long.\n")
	prevEnd := 2 + 3*2 + 1 + 1 // header, two ifs, return, closing brace
	hunk := diffFor("f.go", fmt.Sprintf("@@ -%d +%d @@\n-}\n+}\n", prevEnd, prevEnd))
	if got, _ := scan("f.go", []byte(src), parseDiff(hunk)["f.go"], 30); len(got) != 0 {
		t.Fatalf("edit to the previous function touched the next: %+v", got)
	}
}

// gitRepo makes a repository whose first commit holds a.go, and runs the rest of the test inside it.
func gitRepo(t *testing.T) {
	t.Helper()
	dir := t.TempDir()
	t.Chdir(dir)
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_CONFIG_SYSTEM", os.DevNull)
	for _, args := range [][]string{
		{"init", "-q", "."},
		{"-c", "user.name=t", "-c", "user.email=t@example.com", "commit", "-q", "--allow-empty", "-m", "base"},
	} {
		if out, err := exec.Command("git", args...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	if err := os.WriteFile("a.go", []byte("package p\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{
		{"add", "a.go"},
		{"-c", "user.name=t", "-c", "user.email=t@example.com", "commit", "-q", "-m", "a"},
	} {
		if out, err := exec.Command("git", args...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
}

func TestChangedGoFilesIgnoresDiffPrefixConfig(t *testing.T) {
	gitRepo(t)
	if err := os.WriteFile("a.go", []byte("package p\nfunc f() {}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, cfg := range []string{"diff.noprefix=true", "diff.mnemonicPrefix=true"} {
		if out, err := exec.Command("git", "config", cfg[:strings.Index(cfg, "=")], cfg[strings.Index(cfg, "=")+1:]).CombinedOutput(); err != nil {
			t.Fatalf("git config %s: %v\n%s", cfg, err, out)
		}
	}
	got, err := changedGoFiles("HEAD")
	if err != nil {
		t.Fatal(err)
	}
	if spans, ok := got["a.go"]; !ok || len(spans) != 1 {
		t.Fatalf("a.go not recognised as changed under a non-default diff prefix: %+v", got)
	}
}

func TestChangedGoFilesOmitsDeleted(t *testing.T) {
	gitRepo(t)
	if err := os.Remove("a.go"); err != nil {
		t.Fatal(err)
	}
	got, err := changedGoFiles("HEAD")
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := got["a.go"]; ok {
		t.Fatalf("deleted a.go listed, so run would fail reading it: %+v", got)
	}
}

func TestRunFailsOnUnreadableChangedFile(t *testing.T) {
	gitRepo(t)
	// Untracked, so git lists it without reading it and only the tool's own read can fail.
	if err := os.WriteFile("new.go", []byte("package p\nfunc f() {}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod("new.go", 0); err != nil {
		t.Fatal(err)
	}
	if f, err := os.Open("new.go"); err == nil {
		f.Close()
		t.Skip("file permissions do not stop this user reading (running as root?)")
	}
	if err := run("HEAD", 30); err == nil {
		t.Fatal("run passed although a changed file could not be read")
	}
}

func TestChangedGoFilesIncludesUntracked(t *testing.T) {
	gitRepo(t)
	if err := os.WriteFile("new.go", []byte("package p\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := changedGoFiles("HEAD")
	if err != nil {
		t.Fatal(err)
	}
	spans, ok := got["new.go"]
	if !ok || spans != nil {
		t.Fatalf("untracked new.go want nil spans (every function touched), got %+v (listed %v)", spans, ok)
	}
	if _, ok := got["a.go"]; ok {
		t.Fatalf("unchanged tracked a.go listed: %+v", got)
	}
}

func TestGitErrorCarriesStderr(t *testing.T) {
	gitRepo(t)
	_, err := changedGoFiles("no-such-ref")
	if err == nil || !strings.Contains(err.Error(), "fatal:") {
		t.Fatalf("want git's own message in the error, got %v", err)
	}
}
