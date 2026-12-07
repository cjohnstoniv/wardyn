// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

// Command complexity is a local stand-in for the hosted gocyclo check: it
// computes the cyclomatic complexity of the Go functions a change touches and
// fails above the limit in .golangci.yml. Opt-in; it is not part of the push gate.
//
//	go run ./scripts/complexity [-base origin/main] [-max N]
//
// Counting matches gocyclo: 1 per function, plus 1 for each if, for, range,
// case clause (default included), select comm clause, && and ||. Function
// literals count toward the enclosing declaration. A declaration whose doc
// comment or first line carries a nolint naming gocyclo is skipped, as lint does.
package main

import (
	"flag"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
)

// complexity returns the gocyclo-style cyclomatic complexity of fn.
func complexity(fn *ast.FuncDecl) int {
	n := 1
	ast.Inspect(fn, func(node ast.Node) bool {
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

// span is an inclusive line range.
type span struct{ from, to int }

// over describes one function above the limit.
type over struct {
	name  string
	line  int
	score int
}

// scan parses src and returns the functions over max that overlap a changed
// span. A nil changed slice means every function counts as touched.
func scan(filename string, src []byte, changed []span, max int) ([]over, error) {
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, filename, src, parser.ParseComments)
	if err != nil {
		return nil, err
	}
	var out []over
	for _, d := range f.Decls {
		fn, ok := d.(*ast.FuncDecl)
		if !ok || fn.Body == nil {
			continue
		}
		start, end := fset.Position(fn.Pos()).Line, fset.Position(fn.End()).Line
		if !touched(start, end, changed) || nolintGocyclo(fn, fset, src) {
			continue
		}
		if c := complexity(fn); c > max {
			out = append(out, over{funcName(fn), start, c})
		}
	}
	return out, nil
}

func touched(start, end int, changed []span) bool {
	if changed == nil {
		return true
	}
	for _, s := range changed {
		if s.from <= end && s.to >= start {
			return true
		}
	}
	return false
}

var nolintRE = regexp.MustCompile(`//\s*nolint:[^\n]*\bgocyclo\b`)

func nolintGocyclo(fn *ast.FuncDecl, fset *token.FileSet, src []byte) bool {
	if fn.Doc != nil && nolintRE.MatchString(fn.Doc.Text()) {
		return true
	}
	for _, c := range docList(fn) {
		if nolintRE.MatchString(c.Text) {
			return true
		}
	}
	line := fset.Position(fn.Pos()).Line
	lines := strings.Split(string(src), "\n")
	return line-1 < len(lines) && nolintRE.MatchString(lines[line-1])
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
// from `git diff -U0` output. A pure deletion yields no span.
func parseDiff(diff string) map[string][]span {
	out := map[string][]span{}
	var file string
	for _, l := range strings.Split(diff, "\n") {
		switch {
		case strings.HasPrefix(l, "+++ b/"):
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
			if count > 0 {
				out[file] = append(out[file], span{from, from + count - 1})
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
		if err != nil {
			continue // deleted or renamed away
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

func docList(fn *ast.FuncDecl) []*ast.Comment {
	if fn.Doc == nil {
		return nil
	}
	return fn.Doc.List
}
