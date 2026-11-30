// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"go/ast"
	"go/parser"
	"go/token"
	"testing"
)

// TestCheckReleaseIsWiredToTheManager pins the release check's wiring: the dispatcher runnerRuntimeWith
// builds refuses release_gate and await_gated_start on a run the runner would give no execution only while
// its Config carries CheckRelease: manager.CheckRelease. A nil CheckRelease admits every owned ref. Docker
// and k8s runnerd both build through runnerRuntimeWith, so this one literal covers both.
func TestCheckReleaseIsWiredToTheManager(t *testing.T) {
	file, err := parser.ParseFile(token.NewFileSet(), "production_docker.go", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	var configs, wired int
	for _, decl := range file.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if !ok || fn.Name.Name != "runnerRuntimeWith" || fn.Body == nil {
			continue
		}
		ast.Inspect(fn.Body, func(n ast.Node) bool {
			lit, ok := n.(*ast.CompositeLit)
			if !ok || !isSelectorOf(lit.Type, "runneragent", "Config") {
				return true
			}
			configs++
			for _, el := range lit.Elts {
				kv, ok := el.(*ast.KeyValueExpr)
				if !ok {
					continue
				}
				if key, ok := kv.Key.(*ast.Ident); ok && key.Name == "CheckRelease" && isSelectorOf(kv.Value, "manager", "CheckRelease") {
					wired++
				}
			}
			return true
		})
	}
	if configs != 1 || wired != 1 {
		t.Fatalf("runnerRuntimeWith builds %d runneragent.Config literal(s), %d with CheckRelease: manager.CheckRelease; want exactly 1 of each", configs, wired)
	}
}
