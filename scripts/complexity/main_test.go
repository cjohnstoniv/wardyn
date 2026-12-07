// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"fmt"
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
	got, err := scan("f.go", []byte(src), []span{{second + 1, second + 1}}, 30)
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
	if len(got) != 1 || len(got["a.go"]) != 2 || got["a.go"][0] != (span{10, 12}) || got["a.go"][1] != (span{20, 20}) {
		t.Fatalf("got %+v", got)
	}
}
