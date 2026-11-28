// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// TestMCPSandboxIDCarriesPoolExecutor: a pooled run's create and kill ids carry its pool executor, so the
// sandbox goes where the agent went; an unpooled run's carry "".
func TestMCPSandboxIDCarriesPoolExecutor(t *testing.T) {
	for _, executor := range []string{"exec-b", ""} {
		t.Run("executor="+executor, func(t *testing.T) {
			f := newMCPDispatchFixture(t)
			f.run.RunnerPoolExecutor = executor
			f.setRun(func(r *types.AgentRun, _ *types.RunState) { r.RunnerPoolExecutor = executor })
			var mu sync.Mutex
			var kills []runner.MCPSandboxID
			f.sbx.killFn = func(id runner.MCPSandboxID) {
				mu.Lock()
				defer mu.Unlock()
				kills = append(kills, id)
			}
			f.dispatch()
			if f.sbx.count("create") != 1 {
				t.Fatalf("creates %d, want 1", f.sbx.count("create"))
			}
			if got := f.lastMCPSpec().ID.Executor; got != executor {
				t.Errorf("create id executor = %q, want %q", got, executor)
			}
			f.srv.endMCPSandbox(context.Background(), f.current(), f.st.mcpRowsMem.get(0), mcpEndLimit)
			mu.Lock()
			defer mu.Unlock()
			if len(kills) == 0 {
				t.Fatal("no kill reached the sandboxer")
			}
			for _, id := range kills {
				if id.Executor != executor || id.RunID != f.run.ID {
					t.Errorf("kill id = %+v, want run %s executor %q", id, f.run.ID, executor)
				}
			}
		})
	}
}

// TestMCPSandboxSpecFollowsRun: the spec takes the run's image architectures and its No network setting from
// the run row on every path: create at dispatch, the watcher's restart, and a revive.
func TestMCPSandboxSpecFollowsRun(t *testing.T) {
	arches := []string{"arm64"}
	f := newMCPDispatchFixture(t)
	f.run.ImageArches = arches
	f.setRun(func(r *types.AgentRun, _ *types.RunState) { r.ImageArches = arches })
	f.dispatch()
	if f.sbx.count("create") != 1 {
		t.Fatalf("dispatch creates %d, want 1", f.sbx.count("create"))
	}
	if s := f.lastMCPSpec(); !slices.Equal(s.ImageArches, arches) || s.NoNetwork {
		t.Errorf("create: arches %v no network %v, want %v and false (the run has no preset)", s.ImageArches, s.NoNetwork, arches)
	}
	// The run row is what each later path reads: with the No network preset on it, both fields follow.
	f.setRun(func(r *types.AgentRun, _ *types.RunState) {
		r.WallPreset = &types.WallPresetOnRun{ID: types.WallPresetNoNetwork, Scope: types.WallPresetScopeBuiltin}
	})
	f.crash()
	f.pass()
	if f.sbx.count("create") != 2 {
		t.Fatalf("restart creates %d, want 2", f.sbx.count("create"))
	}
	if s := f.lastMCPSpec(); !slices.Equal(s.ImageArches, arches) || !s.NoNetwork {
		t.Errorf("restart: arches %v no network %v, want %v and true", s.ImageArches, s.NoNetwork, arches)
	}
	f.loseRows()
	f.revive(t, false, false)
	if f.sbx.count("create") != 3 {
		t.Fatalf("revive creates %d, want 3", f.sbx.count("create"))
	}
	if s := f.lastMCPSpec(); !slices.Equal(s.ImageArches, arches) || !s.NoNetwork {
		t.Errorf("revive: arches %v no network %v, want %v and true", s.ImageArches, s.NoNetwork, arches)
	}
}

// TestNoMCPSandboxIDLiteralOutsideHelper: every runner.MCPSandboxID the control plane builds comes from
// mcpSandboxIDAt, so none can leave out the pool executor. It reads this package's non-test Go by path.
func TestNoMCPSandboxIDLiteralOutsideHelper(t *testing.T) {
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatal(err)
	}
	var where []string
	for _, e := range entries {
		name := e.Name()
		if !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		fset := token.NewFileSet()
		file, err := parser.ParseFile(fset, name, nil, parser.SkipObjectResolution)
		if err != nil {
			t.Fatalf("parse %s: %v", name, err)
		}
		for _, decl := range file.Decls {
			fn, _ := decl.(*ast.FuncDecl)
			ast.Inspect(decl, func(n ast.Node) bool {
				lit, ok := n.(*ast.CompositeLit)
				if !ok {
					return true
				}
				if sel, ok := lit.Type.(*ast.SelectorExpr); ok && sel.Sel.Name == "MCPSandboxID" {
					owner := "(package level)"
					if fn != nil {
						owner = fn.Name.Name
					}
					where = append(where, fset.Position(lit.Pos()).String()+" in "+owner)
				}
				return true
			})
		}
	}
	if len(where) != 1 || !strings.HasSuffix(where[0], " in mcpSandboxIDAt") {
		t.Errorf("runner.MCPSandboxID literals: %v; want exactly one, in mcpSandboxIDAt", where)
	}
}

// TestMCPRankFromRows: a server's rank is the count of the run's rows at a lower ordinal, in any row order, so a
// server at a high ordinal still has a rank the runner bounds, and the id carries the ordinal unchanged.
func TestMCPRankFromRows(t *testing.T) {
	run := types.AgentRun{ID: uuid.New()}
	rows := []store.RunMCPSandbox{{Ordinal: 9}, {Ordinal: 2}, {Ordinal: 5}}
	for ordinal, want := range map[int]int{2: 0, 5: 1, 9: 2} {
		row := rows[slices.IndexFunc(rows, func(r store.RunMCPSandbox) bool { return r.Ordinal == ordinal })]
		if id := mcpSandboxIDIn(run, rows, row); id.Rank != want || id.Ordinal != ordinal || id.RunID != run.ID {
			t.Errorf("ordinal %d: id %+v, want rank %d", ordinal, id, want)
		}
	}
}
