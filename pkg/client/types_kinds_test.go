// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package client_test

import (
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"testing"
)

// Every ApprovalKind and GrantKind value internal/types declares has its re-export in this package, under
// its own name: an external module cannot import internal/types, so a kind missing here is one it can
// receive and not name.
func TestEveryApprovalAndGrantKindIsReExported(t *testing.T) {
	root := repoRootForSDKDoc(t)
	consts := func(path string) []*ast.ValueSpec {
		f, err := parser.ParseFile(token.NewFileSet(), path, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		var specs []*ast.ValueSpec
		for _, d := range f.Decls {
			if g, ok := d.(*ast.GenDecl); ok && g.Tok == token.CONST {
				for _, s := range g.Specs {
					specs = append(specs, s.(*ast.ValueSpec))
				}
			}
		}
		return specs
	}
	// reExports maps each SDK constant declared as `Name = types.Other` to Other.
	reExports := map[string]string{}
	for _, vs := range consts(filepath.Join(root, "pkg", "client", "types.go")) {
		for i, n := range vs.Names {
			if i < len(vs.Values) {
				if sel, ok := vs.Values[i].(*ast.SelectorExpr); ok {
					if pkg, ok := sel.X.(*ast.Ident); ok && pkg.Name == "types" {
						reExports[n.Name] = sel.Sel.Name
					}
				}
			}
		}
	}
	for _, vs := range consts(filepath.Join(root, "internal", "types", "types.go")) {
		typ, ok := vs.Type.(*ast.Ident)
		if !ok || (typ.Name != "ApprovalKind" && typ.Name != "GrantKind") {
			continue
		}
		for _, n := range vs.Names {
			if reExports[n.Name] != n.Name {
				t.Errorf("pkg/client/types.go does not declare %s = types.%s (%s)", n.Name, n.Name, typ.Name)
			}
		}
	}
}
