// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package client_test

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Every ApprovalKind and GrantKind value internal/types declares has its re-export in this package: an
// external module cannot import internal/types, so a kind missing here is one it can receive and not name.
func TestEveryApprovalAndGrantKindIsReExported(t *testing.T) {
	root := repoRootForSDKDoc(t)
	f, err := parser.ParseFile(token.NewFileSet(), filepath.Join(root, "internal", "types", "types.go"), nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	sdk, err := os.ReadFile(filepath.Join(root, "pkg", "client", "types.go"))
	if err != nil {
		t.Fatal(err)
	}
	for _, d := range f.Decls {
		g, ok := d.(*ast.GenDecl)
		if !ok || g.Tok != token.CONST {
			continue
		}
		for _, spec := range g.Specs {
			vs := spec.(*ast.ValueSpec)
			typ, ok := vs.Type.(*ast.Ident)
			if !ok || (typ.Name != "ApprovalKind" && typ.Name != "GrantKind") {
				continue
			}
			for _, n := range vs.Names {
				if !strings.Contains(string(sdk), "= types."+n.Name+"\n") {
					t.Errorf("pkg/client/types.go does not re-export %s %s", typ.Name, n.Name)
				}
			}
		}
	}
}
