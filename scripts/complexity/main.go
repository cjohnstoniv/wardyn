// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

// Command complexity is a local stand-in for the hosted gocyclo check: it
// computes the cyclomatic complexity of the Go functions a change touches and
// fails above the limit in .golangci.yml. Opt-in; it is not part of the push gate.
//
//	go run ./scripts/complexity [-base origin/main] [-max N]
//
// Counting matches gocyclo: 1 per function, plus 1 for each if, for, range,
// non-default case clause, non-default select clause, && and ||. Function
// literals count toward the enclosing declaration; a package-scope variable
// assigned a function literal is scored on its own, and _test.go files are
// skipped, as .golangci.yml excludes them, as are generated files and files
// the hosted lint does not build (linux, tags docker and k8s). `//gocyclo:ignore` is honoured. A declaration whose doc comment or
// first line carries a nolint directive naming gocyclo is skipped, as lint does.
package main

import (
	"flag"
	"fmt"
	"go/ast"
	"go/build"
	"go/parser"
	"go/token"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
)

// complexity returns the gocyclo-style cyclomatic complexity of node.
func complexity(node ast.Node) int {
	n := 1
	ast.Inspect(node, func(node ast.Node) bool {
		switch x := node.(type) {
		case *ast.IfStmt, *ast.ForStmt, *ast.RangeStmt:
			n++
		case *ast.CaseClause:
			if x.List != nil { // a default clause does not count, as in gocyclo
				n++
			}
		case *ast.CommClause:
			if x.Comm != nil { // nor does a select's default
				n++
			}
		case *ast.BinaryExpr:
			if x.Op == token.LAND || x.Op == token.LOR {
				n++
			}
		}
		return true
	})
	return n
}

// span is an inclusive line range. del marks a deletion-only hunk: lines were
// removed between line from and from+1 of the new file.
type span struct {
	from, to  int
	del       bool
	directive bool // a deletion that removed a gocyclo exemption line
}

// over describes one function above the limit.
type over struct {
	name  string
	line  int
	score int
}

// unit is one thing gocyclo scores: a function declaration, or a package-scope
// variable assigned a function literal.
type unit struct {
	node ast.Node
	name string
	doc  *ast.CommentGroup
}

// units lists what gocyclo's AnalyzeASTFile visits in f.
func units(f *ast.File) []unit {
	var out []unit
	for _, d := range f.Decls {
		switch decl := d.(type) {
		case *ast.FuncDecl:
			if decl.Body != nil {
				out = append(out, unit{decl, funcName(decl), decl.Doc})
			}
		case *ast.GenDecl:
			for _, sp := range decl.Specs {
				vs, ok := sp.(*ast.ValueSpec)
				if !ok {
					continue
				}
				for _, v := range vs.Values {
					if lit, ok := v.(*ast.FuncLit); ok {
						out = append(out, unit{lit, vs.Names[0].Name, decl.Doc})
					}
				}
			}
		}
	}
	return out
}

var generatedRE = regexp.MustCompile(`(?m)^// Code generated .* DO NOT EDIT\.$`)

// scan parses src and returns the functions over max that overlap a changed
// span. A nil changed slice means every function counts as touched. Test files
// are skipped, as .golangci.yml excludes gocyclo there.
func scan(filename string, src []byte, changed []span, max int) ([]over, error) {
	if strings.HasSuffix(filename, "_test.go") || generatedRE.Match(src) {
		return nil, nil // .golangci.yml excludes tests; exclusions.generated is lax
	}
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, filename, src, parser.ParseComments)
	if err != nil {
		return nil, err
	}
	var out []over
	for _, u := range units(f) {
		start, end := fset.Position(u.node.Pos()).Line, fset.Position(u.node.End()).Line
		docStart := start
		if u.doc != nil {
			docStart = fset.Position(u.doc.Pos()).Line
		}
		if !touched(docStart, start, end, changed) || ignored(u) || nolintGocyclo(u, f, fset) {
			continue
		}
		if c := complexity(u.node); c > max {
			out = append(out, over{u.name, start, c})
		}
	}
	return out, nil
}

// touched reports whether a changed span lands on the unit whose doc comment
// starts at docStart and whose declaration spans start..end. A deletion lands
// inside the unit, or, when it removed a gocyclo exemption, at its doc comment
// or declaration line (hosted lint now sees the unit unexempted).
func touched(docStart, start, end int, changed []span) bool {
	if changed == nil {
		return true
	}
	for _, s := range changed {
		switch {
		case !s.del:
			if s.from <= end && s.to >= docStart {
				return true
			}
		case s.from >= start && s.from < end:
			return true
		case s.directive && s.from+1 >= docStart && s.from+1 <= start:
			return true
		}
	}
	return false
}

// ignored reports gocyclo's own `//gocyclo:ignore` directive on u's doc comment.
func ignored(u unit) bool {
	if u.doc == nil {
		return false
	}
	for _, c := range u.doc.List {
		if strings.HasPrefix(c.Text, "//gocyclo:") && strings.TrimSpace(strings.TrimPrefix(c.Text, "//gocyclo:")) == "ignore" {
			return true
		}
	}
	return false
}

// hostedBuild reports whether the hosted lint compiles file: linux with the
// docker and k8s build tags (Makefile lint target).
func hostedBuild(file string) bool {
	ctx := build.Default
	ctx.GOOS, ctx.GOARCH = "linux", "amd64"
	ctx.BuildTags = []string{"docker", "k8s"}
	ok, err := ctx.MatchFile(filepath.Dir(file), filepath.Base(file))
	return err == nil && ok
}

// nolintDirective reports whether one comment is a real nolint directive that
// covers gocyclo: "nolint" alone or with "all", or a comma-separated linter
// list right after "nolint:" that names it, split on commas and trimmed as
// golangci-lint does. Text after a second "//" is explanation and is never read.
func nolintDirective(text string) bool {
	t, ok := strings.CutPrefix(text, "//")
	if !ok {
		return false
	}
	t = strings.TrimLeft(t, " \t")
	rest, ok := strings.CutPrefix(t, "nolint")
	if !ok {
		return false
	}
	if rest == "" || rest[0] == ' ' || rest[0] == '\t' {
		return true // bare nolint covers every linter
	}
	list, ok := strings.CutPrefix(rest, ":")
	if !ok {
		return false
	}
	list, _, _ = strings.Cut(list, "//") // golangci-lint's rule: another comment may follow the list
	for _, name := range strings.Split(list, ",") {
		if name = strings.ToLower(strings.TrimSpace(name)); name == "gocyclo" || name == "all" {
			return true
		}
	}
	return false
}

// nolintGocyclo reports whether u carries a real directive in its doc comment
// or in a comment on its first line.
func nolintGocyclo(u unit, f *ast.File, fset *token.FileSet) bool {
	if u.doc != nil {
		for _, c := range u.doc.List {
			if nolintDirective(c.Text) {
				return true
			}
		}
	}
	line := fset.Position(u.node.Pos()).Line
	for _, g := range f.Comments {
		for _, c := range g.List {
			if fset.Position(c.Pos()).Line == line && nolintDirective(c.Text) {
				return true
			}
		}
	}
	return false
}

func funcName(fn *ast.FuncDecl) string {
	if fn.Recv == nil || len(fn.Recv.List) == 0 {
		return fn.Name.Name
	}
	t := fn.Recv.List[0].Type
	if s, ok := t.(*ast.StarExpr); ok {
		t = s.X
	}
	if id, ok := t.(*ast.Ident); ok {
		return id.Name + "." + fn.Name.Name
	}
	return fn.Name.Name
}

var (
	limitRE = regexp.MustCompile(`(?s)gocyclo:\s*\n\s*min-complexity:\s*(\d+)`)
	hunkRE  = regexp.MustCompile(`^@@ -\S+ \+(\d+)(?:,(\d+))? @@`)
)

// limitFrom reads gocyclo's min-complexity from .golangci.yml text.
func limitFrom(yml string) (int, error) {
	m := limitRE.FindStringSubmatch(yml)
	if m == nil {
		return 0, fmt.Errorf("no gocyclo min-complexity found")
	}
	return strconv.Atoi(m[1])
}

// parseDiff maps each changed .go file to its changed new-side line spans,
// from `git diff -U0` output. A deletion-only hunk yields a del span at its new-side line.
func parseDiff(diff string) map[string][]span {
	out := map[string][]span{}
	var file string
	cur := -1 // index of the open deletion-only span, or -1
	for _, l := range strings.Split(diff, "\n") {
		switch {
		case cur >= 0 && strings.HasPrefix(l, "-") && !strings.HasPrefix(l, "--- "):
			t := strings.TrimSpace(l[1:])
			if nolintDirective(t) || strings.HasPrefix(t, "//gocyclo:") {
				out[file][cur].directive = true
			}
		case strings.HasPrefix(l, "+++ b/"):
			cur = -1
			file = strings.TrimPrefix(l, "+++ b/")
			if strings.HasSuffix(file, ".go") {
				out[file] = []span{}
			} else {
				file = ""
			}
		case file != "" && strings.HasPrefix(l, "@@"):
			m := hunkRE.FindStringSubmatch(l)
			if m == nil {
				continue
			}
			from, _ := strconv.Atoi(m[1])
			count := 1
			if m[2] != "" {
				count, _ = strconv.Atoi(m[2])
			}
			cur = -1
			if count > 0 {
				out[file] = append(out[file], span{from: from, to: from + count - 1})
			} else {
				out[file] = append(out[file], span{from: from, to: from, del: true})
				cur = len(out[file]) - 1
			}
		}
	}
	return out
}

func git(args ...string) (string, error) {
	b, err := exec.Command("git", args...).Output()
	return string(b), err
}

func main() {
	base := flag.String("base", "origin/main", "ref the change is measured against")
	max := flag.Int("max", 0, "limit (default: gocyclo min-complexity from .golangci.yml)")
	flag.Parse()
	if err := run(*base, *max); err != nil {
		fmt.Fprintln(os.Stderr, "complexity:", err)
		os.Exit(1)
	}
}

func run(base string, max int) error {
	if max == 0 {
		yml, err := os.ReadFile(".golangci.yml")
		if err != nil {
			return err
		}
		if max, err = limitFrom(string(yml)); err != nil {
			return err
		}
	}
	mb, err := git("merge-base", "HEAD", base)
	if err != nil {
		return fmt.Errorf("merge-base with %s: %w", base, err)
	}
	diff, err := git("diff", "-U0", "--no-color", strings.TrimSpace(mb), "--", "*.go")
	if err != nil {
		return err
	}
	failed := 0
	for file, spans := range parseDiff(diff) {
		src, err := os.ReadFile(file)
		if err != nil || !hostedBuild(file) {
			continue // deleted or renamed away, or not built by the hosted lint
		}
		bad, err := scan(file, src, spans, max)
		if err != nil {
			return fmt.Errorf("%s: %w", file, err)
		}
		for _, o := range bad {
			fmt.Printf("%s:%d: %s has cyclomatic complexity %d (limit %d)\n", file, o.line, o.name, o.score, max)
			failed++
		}
	}
	if failed > 0 {
		return fmt.Errorf("%d function(s) over the limit", failed)
	}
	return nil
}
