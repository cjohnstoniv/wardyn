// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package main

// A type in internal/api that embeds store.PG makes the compiler write a wrapper for every one of store.PG's methods on
// it, called or not: about 64-77 MB of api test compile per type, which is what pushed the package toward the runner's
// memory ceiling. A test double holds the store as a named field and goes through overPG instead
// (internal/api/pgover_test.go). This guard keeps new doubles from embedding the store again, and keeps the dispatcher's
// generated methods in step with the table that names them. It reads source only and imports only the standard library.

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"io/fs"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// pgDoublesAllowed are the types that keep an embed: the dispatcher itself, one production type, one test type that
// removes a store method, and two approval services whose extra methods production asserts optional interfaces on.
var pgDoublesAllowed = map[string]bool{
	"pgOver":               true,
	"runnerLossClaim":      true,
	"unpooledStore":        true,
	"pgApprovalService":    true,
	"policyStampPGService": true,
}

// maxPGDoubles is the number of types outside the allowlist that embed the store, directly or through another such
// type, or are defined over such a type. It only goes down: each conversion lowers it to the measured count, so a
// new double fails.
const maxPGDoubles = 97

// storePG is how embedName spells the store's PG, whatever the store import is named.
const storePG = "store.PG"

type typeDecl struct {
	name, at string
	embeds   []string // embedded field types of a struct, or the type an alias or defined type is over
	isStruct bool
	defined  bool // a defined type over another named type (not an alias): it keeps that type's fields, so their promoted methods
}

// embedName reduces a type expression to a name: "store.PG" for the store package's PG under any import name,
// otherwise the bare type name, with a pointer star and type arguments dropped. It is "" for any other shape.
func embedName(e ast.Expr, storeNames map[string]bool) string {
	switch x := e.(type) {
	case *ast.StarExpr:
		return embedName(x.X, storeNames)
	case *ast.ParenExpr:
		return embedName(x.X, storeNames)
	case *ast.IndexExpr:
		return embedName(x.X, storeNames)
	case *ast.IndexListExpr:
		return embedName(x.X, storeNames)
	case *ast.Ident:
		return x.Name
	case *ast.SelectorExpr:
		if id, ok := x.X.(*ast.Ident); ok && storeNames[id.Name] && x.Sel.Name == "PG" {
			return storePG
		}
	}
	return ""
}

// scanAPIPGEmbeds walks every .go file under internal/api, production and test, at any depth, and returns the named
// types that embed the store (directly or through a local type, an alias or a defined type of it) and the anonymous
// struct shapes that do. Types are found at any scope, function-local ones included.
func scanAPIPGEmbeds(t *testing.T, root string) (doubles, anonymous []string) {
	t.Helper()
	var decls []typeDecl
	type shape struct {
		at     string
		embeds []string
	}
	var shapes []shape
	fset := token.NewFileSet()
	err := filepath.WalkDir(filepath.Join(root, "internal", "api"), func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if d.Name() == "testdata" {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") {
			return nil
		}
		f, err := parser.ParseFile(fset, path, nil, parser.SkipObjectResolution)
		if err != nil {
			t.Errorf("parse %s: %v", path, err)
			return nil
		}
		storeNames := map[string]bool{}
		for _, im := range f.Imports {
			if p, _ := strconv.Unquote(im.Path.Value); strings.HasSuffix(p, "/wardyn/internal/store") {
				storeNames[cmpName(im.Name, "store")] = true
			}
		}
		at := func(p token.Pos) string {
			rel, _ := filepath.Rel(root, path)
			return fmt.Sprintf("%s:%d", filepath.ToSlash(rel), fset.Position(p).Line)
		}
		named := map[*ast.StructType]bool{}
		ast.Inspect(f, func(n ast.Node) bool {
			ts, ok := n.(*ast.TypeSpec)
			if !ok {
				return true
			}
			d := typeDecl{name: ts.Name.Name, at: at(ts.Pos())}
			if st, ok := ts.Type.(*ast.StructType); ok {
				named[st] = true
				d.isStruct = true
				for _, fl := range st.Fields.List {
					if len(fl.Names) == 0 {
						d.embeds = append(d.embeds, embedName(fl.Type, storeNames))
					}
				}
			} else {
				d.embeds = []string{embedName(ts.Type, storeNames)}
				d.defined = ts.Assign == token.NoPos
			}
			decls = append(decls, d)
			return true
		})
		ast.Inspect(f, func(n ast.Node) bool {
			if st, ok := n.(*ast.StructType); ok && !named[st] {
				s := shape{at: at(st.Pos())}
				for _, fl := range st.Fields.List {
					if len(fl.Names) == 0 {
						s.embeds = append(s.embeds, embedName(fl.Type, storeNames))
					}
				}
				shapes = append(shapes, s)
			}
			return true
		})
		return nil
	})
	if err != nil {
		t.Fatalf("walk internal/api: %v", err)
	}
	// stands holds every name that is the store or carries it: grown until nothing new joins.
	stands := map[string]bool{storePG: true}
	for grew := true; grew; {
		grew = false
		for _, d := range decls {
			if !stands[d.name] && slices.ContainsFunc(d.embeds, func(e string) bool { return stands[e] }) {
				stands[d.name] = true
				grew = true
			}
		}
	}
	for _, d := range decls {
		// A defined type over a double keeps the double's embedded store and so its promoted methods; one over
		// store.PG itself does not, since a defined type has none of its underlying type's methods.
		carries := func(e string) bool { return stands[e] && (d.isStruct || e != storePG) }
		if (d.isStruct || d.defined) && !pgDoublesAllowed[d.name] && slices.ContainsFunc(d.embeds, carries) {
			doubles = append(doubles, d.at+" "+d.name)
		}
	}
	for _, s := range shapes {
		if slices.ContainsFunc(s.embeds, func(e string) bool { return stands[e] }) {
			anonymous = append(anonymous, s.at)
		}
	}
	slices.Sort(doubles)
	slices.Sort(anonymous)
	return doubles, anonymous
}

func cmpName(id *ast.Ident, def string) string {
	if id != nil {
		return id.Name
	}
	return def
}

func TestAPITestDoublesDoNotEmbedStorePG(t *testing.T) {
	doubles, anonymous := scanAPIPGEmbeds(t, repoRoot(t))
	const fix = "each costs about 64-77 MB of api test compile; hold the store as a named field, PG store.PG, and pass overPG(d) (internal/api/pgover_test.go)"
	if len(anonymous) > 0 {
		t.Errorf("anonymous struct shapes embed store.PG or a type that does; %s:\n  %s", fix, strings.Join(anonymous, "\n  "))
	}
	if len(doubles) > maxPGDoubles {
		t.Errorf("%d types embed store.PG outside the allowlist, over the ceiling of %d; %s:\n  %s", len(doubles), maxPGDoubles, fix, strings.Join(doubles, "\n  "))
	}
}

// pgOverFile parses one file of the dispatcher.
func pgOverFile(t *testing.T, fset *token.FileSet, name string) *ast.File {
	t.Helper()
	f, err := parser.ParseFile(fset, filepath.Join(repoRoot(t), "internal", "api", name), nil, parser.SkipObjectResolution)
	if err != nil {
		t.Fatalf("parse %s: %v", name, err)
	}
	return f
}

// pgOverTableKeys returns the string keys of the pgOverDispatched map literal.
func pgOverTableKeys(t *testing.T, f *ast.File) []string {
	t.Helper()
	var keys []string
	ast.Inspect(f, func(n ast.Node) bool {
		vs, ok := n.(*ast.ValueSpec)
		if !ok || len(vs.Names) != 1 || vs.Names[0].Name != "pgOverDispatched" || len(vs.Values) != 1 {
			return true
		}
		lit, ok := vs.Values[0].(*ast.CompositeLit)
		if !ok {
			t.Fatalf("pgOverDispatched is not a map literal")
		}
		for _, e := range lit.Elts {
			kv, ok := e.(*ast.KeyValueExpr)
			if !ok {
				t.Fatalf("pgOverDispatched has an element that is not key: value")
			}
			bl, ok := kv.Key.(*ast.BasicLit)
			if !ok || bl.Kind != token.STRING {
				t.Fatalf("pgOverDispatched has a key that is not a string literal")
			}
			k, _ := strconv.Unquote(bl.Value)
			keys = append(keys, k)
		}
		return false
	})
	if len(keys) == 0 {
		t.Fatalf("pgOverDispatched not found or empty in pgover_test.go")
	}
	return keys
}

// fieldTypes lists one type string per parameter (a field naming several parameters repeats), with the parameter
// names alongside when the fields have them.
func fieldTypes(fl *ast.FieldList) (typ, names []string) {
	if fl == nil {
		return nil, nil
	}
	for _, f := range fl.List {
		ts := types.ExprString(f.Type)
		if len(f.Names) == 0 {
			typ = append(typ, ts)
			continue
		}
		for _, n := range f.Names {
			typ = append(typ, ts)
			names = append(names, n.Name)
		}
	}
	return typ, names
}

func isIdent(e ast.Expr, name string) bool {
	id, ok := e.(*ast.Ident)
	return ok && id.Name == name
}

func identNames(es []ast.Expr) []string {
	var out []string
	for _, e := range es {
		id, ok := e.(*ast.Ident)
		if !ok {
			return nil
		}
		out = append(out, id.Name)
	}
	return out
}

// dispatchProblem returns "" when fd has exactly the dispatch shape, else what is wrong:
//
//	if o, ok := p.o.(interface{ M(<own param types>) (<own results>) }); ok { return o.M(<params in order>) }
//	return p.PG.M(<params in order>)
//
// with a variadic parameter forwarded with "...".
func dispatchProblem(fd *ast.FuncDecl) string {
	if fd.Recv == nil || len(fd.Recv.List[0].Names) != 1 || fd.Body == nil || len(fd.Body.List) != 2 {
		return "body is not the two statements of a dispatch"
	}
	recv := fd.Recv.List[0].Names[0].Name
	name := fd.Name.Name
	ptypes, pnames := fieldTypes(fd.Type.Params)
	rtypes, _ := fieldTypes(fd.Type.Results)
	if len(pnames) != len(ptypes) {
		return "has an unnamed parameter"
	}
	variadic := len(ptypes) > 0 && strings.HasPrefix(ptypes[len(ptypes)-1], "...")

	ifs, ok := fd.Body.List[0].(*ast.IfStmt)
	if !ok || ifs.Else != nil || ifs.Init == nil {
		return "first statement is not an if with an init and no else"
	}
	as, ok := ifs.Init.(*ast.AssignStmt)
	if !ok || as.Tok != token.DEFINE || len(as.Lhs) != 2 || len(as.Rhs) != 1 {
		return "if init is not `o, ok := p.o.(interface{...})`"
	}
	oID, ok1 := as.Lhs[0].(*ast.Ident)
	okID, ok2 := as.Lhs[1].(*ast.Ident)
	ta, ok3 := as.Rhs[0].(*ast.TypeAssertExpr)
	if !ok1 || !ok2 || !ok3 || ta.Type == nil {
		return "if init is not `o, ok := p.o.(interface{...})`"
	}
	if sel, ok := ta.X.(*ast.SelectorExpr); !ok || sel.Sel.Name != "o" || !isIdent(sel.X, recv) {
		return "asserts something other than " + recv + ".o"
	}
	it, ok := ta.Type.(*ast.InterfaceType)
	if !ok || len(it.Methods.List) != 1 || len(it.Methods.List[0].Names) != 1 || it.Methods.List[0].Names[0].Name != name {
		return "asserted interface is not exactly the method " + name
	}
	ift, ok := it.Methods.List[0].Type.(*ast.FuncType)
	if !ok {
		return "asserted interface method is not a function"
	}
	itypes, inames := fieldTypes(ift.Params)
	irtypes, _ := fieldTypes(ift.Results)
	if len(inames) != 0 || !slices.Equal(itypes, ptypes) || !slices.Equal(irtypes, rtypes) {
		return "asserted interface method does not have the method's own parameter and result types"
	}
	if c, ok := ifs.Cond.(*ast.Ident); !ok || c.Name != okID.Name {
		return "if condition is not the assertion's ok"
	}
	if len(ifs.Body.List) != 1 {
		return "if body is not a single return"
	}
	if p := callProblem(ifs.Body.List[0], func(f ast.Expr) bool {
		s, ok := f.(*ast.SelectorExpr)
		return ok && s.Sel.Name == name && isIdent(s.X, oID.Name)
	}, pnames, variadic); p != "" {
		return "if body: " + p
	}
	if p := callProblem(fd.Body.List[1], func(f ast.Expr) bool {
		s, ok := f.(*ast.SelectorExpr)
		if !ok || s.Sel.Name != name {
			return false
		}
		in, ok := s.X.(*ast.SelectorExpr)
		return ok && in.Sel.Name == "PG" && isIdent(in.X, recv)
	}, pnames, variadic); p != "" {
		return "final return: " + p
	}
	return ""
}

// callProblem checks that st is `return <callee>(<names in order>)`, with "..." on the last when variadic.
func callProblem(st ast.Stmt, callee func(ast.Expr) bool, names []string, variadic bool) string {
	rs, ok := st.(*ast.ReturnStmt)
	if !ok || len(rs.Results) != 1 {
		return "is not a return of one call"
	}
	c, ok := rs.Results[0].(*ast.CallExpr)
	if !ok || !callee(c.Fun) {
		return "does not call the expected method"
	}
	if !slices.Equal(identNames(c.Args), names) || c.Ellipsis.IsValid() != variadic {
		return "does not pass the parameters in order (variadic forwarded with ...)"
	}
	return ""
}

func TestAPIPGOverDispatchMethodsMatchTable(t *testing.T) {
	fset := token.NewFileSet()
	table := pgOverTableKeys(t, pgOverFile(t, fset, "pgover_test.go"))
	var declared []string
	for _, d := range pgOverFile(t, fset, "pgover_methods_test.go").Decls {
		fd, ok := d.(*ast.FuncDecl)
		if !ok {
			continue
		}
		if fd.Recv == nil || embedName(fd.Recv.List[0].Type, nil) != "pgOver" {
			t.Errorf("pgover_methods_test.go:%d: %s is not a method of pgOver", fset.Position(fd.Pos()).Line, fd.Name.Name)
			continue
		}
		declared = append(declared, fd.Name.Name)
		if p := dispatchProblem(fd); p != "" {
			t.Errorf("pgover_methods_test.go:%d: %s: %s", fset.Position(fd.Pos()).Line, fd.Name.Name, p)
		}
	}
	slices.Sort(table)
	slices.Sort(declared)
	if !slices.Equal(table, declared) {
		t.Errorf("pgOverDispatched and the methods declared on pgOver differ: only in the table %v, only declared %v",
			subtract(table, declared), subtract(declared, table))
	}
	if d := slices.Compact(slices.Clone(declared)); len(d) != len(declared) {
		t.Errorf("pgover_methods_test.go declares a method twice")
	}
}

func subtract(a, b []string) []string {
	var out []string
	for _, s := range a {
		if !slices.Contains(b, s) {
			out = append(out, s)
		}
	}
	return out
}
