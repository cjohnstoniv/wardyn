// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

// Command apioverlay writes a Go build overlay (go build -overlay) that blanks the top-level test functions a
// `go test -run R` would never select, so the test binary compiles only the tests a step runs. internal/api's test
// compile is the memory peak of every CI job that builds it; see scripts/ci-api-prebuild.sh.
//
//	apioverlay -dir <pkg dir> -tags <list> -list
//	apioverlay -dir <pkg dir> -tags <list> -keep <R> -out <dir>
//
// -list prints the sorted names of the package's top-level tests. -keep writes <dir>/overlay.json and the blanked copies
// in <dir>/src, plus kept.list (what the binary will list) and expected.list (the names R selects). It never imports the
// package it reads. An R it cannot prove Go treats as one plain regexp is not applied: every test is kept and
// <dir>/full-source records R, with no expected.list, so nothing can read an unprojected build as a projected one.
package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"go/ast"
	"go/build"
	"go/parser"
	"go/token"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

func main() { os.Exit(run(os.Args[1:], os.Stdout, os.Stderr)) }

func run(args []string, stdout, stderr io.Writer) int {
	fl := flag.NewFlagSet("apioverlay", flag.ContinueOnError)
	fl.SetOutput(stderr)
	dir := fl.String("dir", "", "the package directory")
	tags := fl.String("tags", "", "build tags, comma separated")
	list := fl.Bool("list", false, "print the sorted top-level test names")
	keep := fl.String("keep", "", "the `-run` selector to keep tests for")
	out := fl.String("out", "", "with -keep: the output directory")
	if err := fl.Parse(args); err != nil {
		return 2
	}
	keepSet := false
	fl.Visit(func(f *flag.Flag) { keepSet = keepSet || f.Name == "keep" })
	if *dir == "" || *list == keepSet || keepSet && *out == "" {
		fmt.Fprintln(stderr, "usage: apioverlay -dir <pkg dir> [-tags <list>] (-list | -keep <R> -out <dir>)")
		return 2
	}
	p, err := load(*dir, *tags)
	if err == nil && *list {
		for _, t := range p.tests {
			fmt.Fprintln(stdout, t.name)
		}
		return 0
	}
	if err == nil {
		err = p.keep(*keep, *out, *tags, stderr)
	}
	if err != nil {
		fmt.Fprintln(stderr, "apioverlay:", err)
		return 1
	}
	return 0
}

type testFunc struct {
	name string
	decl *ast.FuncDecl
	u    *unit
}

// unit is one parsed test file.
type unit struct {
	path  string
	src   []byte
	f     *ast.File
	tests []*testFunc
}

type pkg struct {
	dir   string
	fset  *token.FileSet
	units []*unit
	tests []*testFunc // sorted by name
}

// load reads the package's test files the way go test selects them: host GOOS and GOARCH, plus the given tags.
func load(dir, tags string) (*pkg, error) {
	abs, err := filepath.Abs(dir)
	if err != nil {
		return nil, err
	}
	ctx := build.Default
	ctx.BuildTags = slices.DeleteFunc(strings.Split(tags, ","), func(s string) bool { return s == "" })
	bp, err := ctx.ImportDir(abs, 0)
	if err != nil {
		return nil, err
	}
	if len(bp.XTestGoFiles) > 0 {
		return nil, fmt.Errorf("external test files %v are not supported", bp.XTestGoFiles)
	}
	p := &pkg{dir: abs, fset: token.NewFileSet()}
	for _, name := range bp.TestGoFiles {
		u, err := p.parse(filepath.Join(abs, name))
		if err != nil {
			return nil, err
		}
		p.units = append(p.units, u)
		p.tests = append(p.tests, u.tests...)
	}
	slices.SortFunc(p.tests, func(a, b *testFunc) int { return strings.Compare(a.name, b.name) })
	for i, t := range p.tests {
		if i > 0 && p.tests[i-1].name == t.name {
			return nil, fmt.Errorf("duplicate test name %s", t.name)
		}
	}
	if len(p.tests) == 0 {
		return nil, errors.New("no top-level test found")
	}
	return p, nil
}

func (p *pkg) parse(path string) (*unit, error) {
	src, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	f, err := parser.ParseFile(p.fset, path, src, parser.ParseComments)
	if err != nil {
		return nil, err
	}
	u := &unit{path: path, src: src, f: f}
	tname := importName(f, "testing")
	for _, d := range f.Decls {
		fd, ok := d.(*ast.FuncDecl)
		if !ok || fd.Recv != nil {
			continue
		}
		isTest, err := classify(fd, tname)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", path, err)
		}
		if isTest {
			u.tests = append(u.tests, &testFunc{name: fd.Name.Name, decl: fd, u: u})
		}
	}
	return u, nil
}

// importName is the file's local name for an import path, "" when it is not imported by a usable name.
func importName(f *ast.File, path string) string {
	for _, im := range f.Imports {
		if im.Path.Value != strconv.Quote(path) {
			continue
		}
		if im.Name == nil {
			return path
		}
		if im.Name.Name == "_" || im.Name.Name == "." {
			return ""
		}
		return im.Name.Name
	}
	return ""
}

// hasPrefix is cmd/go's isTest: the prefix, then nothing or a character that is not a lower-case letter.
func hasPrefix(name, prefix string) bool {
	rest, ok := strings.CutPrefix(name, prefix)
	if !ok {
		return false
	}
	r, _ := utf8.DecodeRuneInString(rest)
	return rest == "" || !unicode.IsLower(r)
}

// hasParam reports whether fd is func(*<testing>.<arg>) with no result and no type parameter.
func hasParam(fd *ast.FuncDecl, testing, arg string) bool {
	ft := fd.Type
	if testing == "" || ft.TypeParams != nil || ft.Results != nil && len(ft.Results.List) > 0 || len(ft.Params.List) != 1 || len(ft.Params.List[0].Names) > 1 {
		return false
	}
	star, ok := ft.Params.List[0].Type.(*ast.StarExpr)
	if !ok {
		return false
	}
	sel, ok := star.X.(*ast.SelectorExpr)
	if !ok {
		return false
	}
	x, ok := sel.X.(*ast.Ident)
	return ok && x.Name == testing && sel.Sel.Name == arg
}

// classify follows `go help testfunc`: TestMain(*testing.M) is the harness, not a test; a Fuzz or Example name, and a
// Test or Benchmark name of any other shape, is unsupported and fails closed.
func classify(fd *ast.FuncDecl, testing string) (bool, error) {
	name := fd.Name.Name
	if hasPrefix(name, "Fuzz") || hasPrefix(name, "Example") {
		return false, fmt.Errorf("%s: Fuzz and Example functions are not supported", name)
	}
	arg := ""
	switch {
	case hasPrefix(name, "Test"):
		arg = "T"
	case hasPrefix(name, "Benchmark"):
		arg = "B"
	default:
		return false, nil
	}
	if name == "TestMain" && hasParam(fd, testing, "M") {
		return false, nil
	}
	if !hasParam(fd, testing, arg) {
		return false, fmt.Errorf("%s has the name of a test and the shape of none", name)
	}
	return true, nil
}

// representable: every byte of R is one Go's -run leaves alone (testing/match.go rewrite and its split on `/`, spaces,
// nonprintable runes, `[`, `\` and `{` all change the pattern), and R has no flag group.
func representable(r string) bool {
	for i := 0; i < len(r); i++ {
		c := r[i]
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || strings.IndexByte("_^$|().*+?", c) >= 0) {
			return false
		}
	}
	return !strings.Contains(r, "(?")
}

// referenced: the names of tests that occur as an identifier outside their own declaration, in any test file.
func (p *pkg) referenced() map[string]bool {
	own := map[string]*ast.FuncDecl{}
	for _, t := range p.tests {
		own[t.name] = t.decl
	}
	ref := map[string]bool{}
	for _, u := range p.units {
		ast.Inspect(u.f, func(n ast.Node) bool {
			if id, ok := n.(*ast.Ident); ok {
				if d, isTest := own[id.Name]; isTest && (id.Pos() < d.Pos() || id.Pos() >= d.End()) {
					ref[id.Name] = true
				}
			}
			return true
		})
	}
	return ref
}

func (p *pkg) keep(r, out, tags string, warn io.Writer) error {
	out, err := filepath.Abs(out)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Join(out, "src"), 0o755); err != nil {
		return err
	}
	for _, stale := range []string{"expected.list", "full-source"} {
		if err := os.Remove(filepath.Join(out, stale)); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	all := names(p.tests)
	if !representable(r) {
		fmt.Fprintln(warn, "apioverlay: selector not representable; compiling every test")
		return writeAll(out, map[string]string{"full-source": r, "overlay.json": "{\"Replace\":{}}\n", "kept.list": lines(all)})
	}
	re, err := regexp.Compile(r)
	if err != nil {
		return err
	}
	ref := p.referenced()
	var kept, expected []string
	drop := map[*unit][]*testFunc{}
	for _, t := range p.tests {
		m := re.MatchString(t.name)
		if m {
			expected = append(expected, t.name)
		}
		if m || ref[t.name] {
			kept = append(kept, t.name)
		} else {
			drop[t.u] = append(drop[t.u], t)
		}
	}
	if len(expected) == 0 {
		return fmt.Errorf("selector %q matches no test", r)
	}
	replace, err := p.blankFiles(drop, out, tags)
	if err != nil {
		return err
	}
	ov, err := json.Marshal(map[string]map[string]string{"Replace": replace})
	if err != nil {
		return err
	}
	return writeAll(out, map[string]string{"overlay.json": string(ov) + "\n", "kept.list": lines(kept), "expected.list": lines(expected)})
}

func names(ts []*testFunc) []string {
	var s []string
	for _, t := range ts {
		s = append(s, t.name)
	}
	return s
}

func lines(s []string) string {
	if len(s) == 0 {
		return ""
	}
	return strings.Join(s, "\n") + "\n"
}

func writeAll(out string, files map[string]string) error {
	for name, body := range files {
		if err := os.WriteFile(filepath.Join(out, name), []byte(body), 0o644); err != nil {
			return err
		}
	}
	return nil
}

// blankFiles writes a copy of each file with its dropped tests blanked and returns the overlay's Replace map.
func (p *pkg) blankFiles(drop map[*unit][]*testFunc, out, tags string) (map[string]string, error) {
	type copyOf struct {
		u    *unit
		src  []byte
		fset *token.FileSet
		f    *ast.File
		path string
	}
	var copies []*copyOf
	var unnamed []string
	for _, u := range p.units {
		if len(drop[u]) == 0 {
			continue
		}
		if err := noDirectives(u); err != nil {
			return nil, err
		}
		src := slices.Clone(u.src)
		for _, t := range drop[u] {
			from, to := t.decl.Pos(), t.decl.End()
			if t.decl.Doc != nil {
				from = t.decl.Doc.Pos()
			}
			blank(src[p.fset.File(from).Offset(from):p.fset.File(to).Offset(to)])
		}
		fset := token.NewFileSet()
		f, err := parser.ParseFile(fset, u.path, src, parser.ParseComments)
		if err != nil {
			return nil, fmt.Errorf("blanked %s does not parse: %w", u.path, err)
		}
		for _, im := range f.Imports {
			if im.Name == nil {
				unnamed = append(unnamed, strings.Trim(im.Path.Value, `"`))
			} else if im.Name.Name == "." {
				return nil, fmt.Errorf("%s: dot import %s is not supported", u.path, im.Path.Value)
			}
		}
		copies = append(copies, &copyOf{u: u, src: src, fset: fset, f: f, path: filepath.Join(out, "src", filepath.Base(u.path))})
	}
	pkgNames, err := p.packageNames(unnamed, tags)
	if err != nil {
		return nil, err
	}
	replace := map[string]string{}
	for _, c := range copies {
		body := blankImports(c.src, c.fset, c.f, pkgNames)
		if err := os.WriteFile(c.path, body, 0o644); err != nil {
			return nil, err
		}
		replace[c.u.path] = c.path
	}
	return replace, nil
}

// noDirectives refuses a file with a `//go:` comment other than //go:build: blanking a function could orphan its directive.
func noDirectives(u *unit) error {
	for _, cg := range u.f.Comments {
		for _, c := range cg.List {
			if strings.HasPrefix(c.Text, "//go:") && c.Text != "//go:build" && !strings.HasPrefix(c.Text, "//go:build ") {
				return fmt.Errorf("%s: %q is a compiler directive; not supported in a file with a blanked test", u.path, c.Text)
			}
		}
	}
	return nil
}

// blank overwrites b with spaces, keeping each newline so line numbers stay the same.
func blank(b []byte) {
	for i, c := range b {
		if c != '\n' {
			b[i] = ' '
		}
	}
}

// packageNames maps each import path to its package name, from one go list over all of them.
func (p *pkg) packageNames(paths []string, tags string) (map[string]string, error) {
	got := map[string]string{}
	if len(paths) == 0 {
		return got, nil
	}
	slices.Sort(paths)
	paths = slices.Compact(paths)
	args := []string{"list", "-e", "-f", "{{.ImportPath}} {{.Name}}"}
	if tags != "" {
		args = append(args, "-tags", tags)
	}
	cmd := exec.Command("go", append(args, paths...)...)
	cmd.Dir = p.dir
	cmd.Env = append(os.Environ(), "GOFLAGS=")
	b, err := cmd.Output()
	if err != nil {
		var ee *exec.ExitError
		if errors.As(err, &ee) && len(ee.Stderr) > 0 {
			return nil, fmt.Errorf("go list: %w: %s", err, strings.TrimSpace(string(ee.Stderr)))
		}
		return nil, fmt.Errorf("go list: %w", err)
	}
	for _, l := range strings.Split(strings.TrimSpace(string(b)), "\n") {
		if path, name, ok := strings.Cut(l, " "); ok && name != "" {
			got[path] = name
		}
	}
	for _, path := range paths {
		if got[path] == "" {
			return nil, fmt.Errorf("go list found no package name for import %q", path)
		}
	}
	return got, nil
}

// blankImports rewrites each import the blanked file no longer uses to `_ "path"`, on the same line.
func blankImports(src []byte, fset *token.FileSet, f *ast.File, pkgNames map[string]string) []byte {
	used := map[string]bool{}
	ast.Inspect(f, func(n ast.Node) bool {
		if sel, ok := n.(*ast.SelectorExpr); ok {
			if x, ok := sel.X.(*ast.Ident); ok && x.Obj == nil {
				used[x.Name] = true
			}
		}
		return true
	})
	type edit struct{ from, to int }
	var edits []edit
	for _, im := range f.Imports {
		name := ""
		if im.Name != nil {
			name = im.Name.Name
		} else {
			name = pkgNames[strings.Trim(im.Path.Value, `"`)]
		}
		if name == "_" || used[name] {
			continue
		}
		to := fset.File(im.Path.Pos()).Offset(im.Path.Pos())
		from := to
		if im.Name != nil {
			from = fset.File(im.Name.Pos()).Offset(im.Name.Pos())
		}
		edits = append(edits, edit{from, to})
	}
	for i := len(edits) - 1; i >= 0; i-- {
		e := edits[i]
		src = append(src[:e.from:e.from], append([]byte("_ "), src[e.to:]...)...)
	}
	return src
}
