// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"maps"
	"os"
	"slices"
	"strings"
	"testing"
)

// The census guard for the final seal (run_policy_seal.go). It reads syntax only
// and fails when
//
//   - a late host addition appears, or one goes, that lateAddCensus does not
//     list (a union helper call, an append to an allowlist, an allowlist
//     assigned from a call, a variable or an append onto another list, a whole
//     Policy replaced by a call's result, allow_all_egress set to anything but
//     false or nil);
//   - a sealed path (dispatchRun, reviveRunProxy) does not call the seal once,
//     before its ceiling re-assertion, or after the seal adds a host itself or
//     hands the sealed value to anything that can reach a late addition (the
//     walk stops at a sealed path, which seals its own run, and at a detached
//     flow, which carries another run);
//   - a function that hands a policy to a proxy or a runner (proxySinks) is
//     reachable other than from after a sealed path's seal.
//
// Calls resolve by name, so a method sharing a widening function's name counts
// as one (the safe error), and a function passed as a value is not seen as a
// call: a path that wants that shape has to be listed by hand, which is the
// point of making it fail first. A call qualified by a name the file imports
// (uuid.New, errors.New) is the imported package's function and never one
// declared here, so it is no edge (importQualified), unless the function or
// the package declares that name too: a receiver, parameter or local that
// shadows an import keeps its method calls' edges.

// lateAddCensus is every late host addition in the package, as
// "file function" and how many it holds. A new one is only listed once it runs
// before the seal on every path that dispatches or revives a run.
var lateAddCensus = map[string]int{
	"run_policy_seal.go boundarySealEgress":                     2, // the seal's own overlay: it narrows, never adds
	"boundary.go validateBoundarySpec":                          1,
	"inline_policy_bounds.go narrowUserInlinePolicy":            1,
	"cli_kubectl.go authorKubectlCLI":                           1,
	"profile.go handleSynthesizeProfile":                        1,
	"run_policy_resolution.go boundRunUserSpecDrops":            1,
	"runs_dispatch_gitbroker.go confineGitBrokerEgress":         1,
	"components_run.go expand":                                  1,
	"integrations_run.go applyIntegrationRequirement":           1,
	"policy_preview.go unionPreviewWorkspaceEgress":             1,
	"provider_azure.go authorAzureInjection":                    1,
	"provider_subscription.go authorOAuthSentinelGrant":         1,
	"run_derived_egress.go deriveRunEgress":                     3,
	"run_overrides_apply.go applyHostOverrides":                 1,
	"run_overrides_apply.go applyRunEgressOverrides":            3, // the person's allow_all_egress edit at resolve, before the clamp and the seal; the third records a false narrowing the census reads only as a variable
	"run_overrides_apply.go applyRunHostOverrides":              1,
	"run_overrides_apply.go boundOverrideAdds":                  1,
	"run_mcp_policy.go mcpSamePolicy":                           2, // a server's hosts into its MCP sandbox's policy, and the brokered-host denies; that policy's own finish seals it (mcpPolicyFinish)
	"run_mcp_policy.go mcpOwnPolicy":                            1, // the own spec's private-literal drop, a narrowing, as boundRunUserSpecDrops' own
	"run_policy_provenance.go canonicalKnobs":                   1,
	"runs_autonomy.go autonomyPostureSpec":                      2,
	"runs_autonomy.go unionADOEntraLane":                        1,
	"runs_cli_github.go confineBrokerEgress":                    1,
	"runs_create_requirements.go applyWorkspaceRequirementsFor": 1,
	"runs_dispatch.go planArtifactRedirection":                  1,
	"runs_dispatch_ado_inject.go authorADOEntraInjection":       2,
	"runs_dispatch_cli_aws.go authorAWSCLI":                     1,
	"runs_dispatch_cli_azure.go authorAzureCLI":                 1,
	"runs_dispatch_llm.go applyBedrockTransport":                1,
	"runs_dispatch_provider.go authorKeyLane":                   1, // resolveProviderLane's key lane grant, moved out for the lint limits
	"workspace_egress.go confinedEgressDomains":                 1,
	"workspace_egress.go unionSiteConfigScmHosts":               1,
	"workspace_egress.go unionWorkspaceEgress":                  3,
	"workspace_egress_github.go unionDirectGitHubEgress":        1,
	"workload_policy_pin.go launchPolicyDigest":                 1, // the pin's digest form of a copy of the fold's spec; it returns a digest, never a policy
	"egress_list_commit.go unitMaterializePayload":              1, // a unit's stored ceiling rewritten to its list source's entries, for the governance write; no run's policy
	"run_children.go childRunParentPolicy":                      1, // a parent's current policy, kept only as the bound a child run is measured against (policyWiderAt); no run is built from it, and the child's own create is sealed at its dispatch
}

// unionHelpers are the allowlist and denylist unions; their bodies, and the seal's own, are not sites.
var unionHelpers = []string{"unionAllowedDomains", "unionDeniedDomains", "unionDomains"}

// clonedSites hold their site on their own clone of a spec and hand it to no policy: canonicalKnobs
// is setBy's comparison form, and setBy keeps only a provenance map, so reaching it after a seal
// (composeChain steps it for path_provenance) adds no host. boundarySealEgress builds the boundary's
// seal overlay on a fresh value cloned from the boundary's lists; outerLayers puts it in a seal layer,
// whose egress only the seal's own meet (sealPolicy, a narrowing) applies to a policy and the
// withholding reads to withhold, so a reader of the layers after a seal (runADOCap, which reads a
// layer's cap) adds no host. Each is still a census site; a caller that put its result in a policy
// would be that caller's own site.
var clonedSites = []string{"canonicalKnobs", "boundarySealEgress"}

// sealedPaths is each path that dispatches or revives a run: the ceiling
// re-assertion that must follow its seal (it withholds credentials against the
// layers the seal read, #3238), and the variable holding what it seals.
var sealedPaths = map[string]struct{ reassert, sealed string }{
	"dispatchRun":    {"reassertCeilingDenies", "policy"},
	"reviveRunProxy": {"reassertProxyCeiling", "cfg"},
}

// sealedHandovers are the functions a sealed path hands its sealed value to after the seal that only pass it
// on: the census resolves the parameter that receives it from the argument's position in the call and the
// function's declaration, and walks on from the calls in the function's body handed that parameter, not from
// every call in it. A handover with a site of its own, a parameter it cannot resolve or one it hands to no call
// fails, and every entry must be handed a sealed value (TestEveryLateHostAdditionIsSealed).
// completeSpecKeepFinal (dispatchRun's last spec steps, moved out for the lint limits) hands policy to the mask
// manifest only. Its MCP sandbox step is handed the sandbox spec, as dispatchRun handed it before the move: each
// server's policy is its own fresh value (mcpSamePolicy clones the run's lists, mcpOwnPolicy starts from the
// server's authored spec), sealed by mcpPolicyFinish against the run's layers, and the agent's proxy config
// gains only relay targets (setMCPRelay), never a host.
var sealedHandovers = []string{"completeSpecKeepFinal"}

// mentionsIdent reports whether e holds the identifier name, as callMentions reads an argument.
func mentionsIdent(e ast.Expr, name string) bool {
	found := false
	ast.Inspect(e, func(n ast.Node) bool {
		if id, ok := n.(*ast.Ident); ok && id.Name == name {
			found = true
		}
		return !found
	})
	return found
}

// paramAt is the name of fn's parameter at argument position i, or "" when it has none (an unnamed or blank
// parameter, or past the last one that is not variadic).
func paramAt(fn *ast.FuncDecl, i int) string {
	pos := 0
	for _, field := range fn.Type.Params.List {
		n := max(len(field.Names), 1)
		_, variadic := field.Type.(*ast.Ellipsis)
		if i < pos+n || variadic {
			if len(field.Names) == 0 {
				return ""
			}
			name := field.Names[min(i-pos, n-1)].Name
			if name == "_" {
				return ""
			}
			return name
		}
		pos += n
	}
	return ""
}

// importNames are the names f calls its imports by: the import's own name, else its path's last element. A package
// whose name differs from that element keeps its calls as edges, the safe error.
func importNames(f *ast.File) map[string]bool {
	out := map[string]bool{}
	for _, imp := range f.Imports {
		path := strings.Trim(imp.Path.Value, "\"`")
		name := path[strings.LastIndex(path, "/")+1:]
		if imp.Name != nil {
			name = imp.Name.Name
		}
		out[name] = true
	}
	return out
}

// importQualified reports whether call is pkg.F for a name pkg the file imports and declared does not hold: the
// imported package's F, never this package's (uuid.New is not the server's New). A name the enclosing function or
// the package declares shadows the import there, so a call on it keeps its edge.
func importQualified(call *ast.CallExpr, pkgs, declared map[string]bool) bool {
	sel, ok := call.Fun.(*ast.SelectorExpr)
	if !ok {
		return false
	}
	x, ok := sel.X.(*ast.Ident)
	return ok && pkgs[x.Name] && !declared[x.Name]
}

// packageNames are the names the files declare at package level: functions, variables, constants and types.
func packageNames(files map[string]*ast.File) map[string]bool {
	out := map[string]bool{}
	for _, f := range files {
		for _, d := range f.Decls {
			switch d := d.(type) {
			case *ast.FuncDecl:
				if d.Recv == nil {
					out[d.Name.Name] = true
				}
			case *ast.GenDecl:
				for _, s := range d.Specs {
					switch s := s.(type) {
					case *ast.ValueSpec:
						for _, id := range s.Names {
							out[id.Name] = true
						}
					case *ast.TypeSpec:
						out[s.Name.Name] = true
					}
				}
			}
		}
	}
	return out
}

// declaredIn is top plus every name fn declares anywhere: its receiver, type parameters, parameters and results,
// and each name a :=, a var, const or type statement, a range clause or a function literal's fields bind. One scope
// for the whole function keeps more edges than Go's nested scopes would, the safe error.
func declaredIn(fn *ast.FuncDecl, top map[string]bool) map[string]bool {
	out := maps.Clone(top)
	bind := func(es ...ast.Expr) {
		for _, e := range es {
			if id, ok := e.(*ast.Ident); ok {
				out[id.Name] = true
			}
		}
	}
	ast.Inspect(fn, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.Field:
			for _, id := range n.Names {
				out[id.Name] = true
			}
		case *ast.ValueSpec:
			for _, id := range n.Names {
				out[id.Name] = true
			}
		case *ast.TypeSpec:
			out[n.Name.Name] = true
		case *ast.AssignStmt:
			if n.Tok == token.DEFINE {
				bind(n.Lhs...)
			}
		case *ast.RangeStmt:
			if n.Tok == token.DEFINE {
				bind(n.Key, n.Value)
			}
		}
		return true
	})
	return out
}

// proxySinks are the calls that hand a policy to a proxy or a runner.
var proxySinks = []string{"keepRunProxyConfig", "storeRunProxyConfig", "CreateSandbox"}

type lateAdd struct {
	file, fn string
	line     int
	pos      token.Pos
	union    bool
}

func mentionsField(e ast.Expr, field string) bool {
	found := false
	ast.Inspect(e, func(n ast.Node) bool {
		if sel, ok := n.(*ast.SelectorExpr); ok && sel.Sel.Name == field {
			found = true
		}
		return !found
	})
	return found
}

// handsOver reports whether call is given ident, as an argument or as its receiver.
func handsOver(call *ast.CallExpr, ident string) bool {
	if sel, ok := call.Fun.(*ast.SelectorExpr); ok {
		found := false
		ast.Inspect(sel.X, func(n ast.Node) bool {
			found = found || isBare(asExpr(n), ident)
			return !found
		})
		if found {
			return true
		}
	}
	return callMentions(call, ident)
}

func asExpr(n ast.Node) ast.Expr {
	e, _ := n.(ast.Expr)
	return e
}

func isField(e ast.Expr, field string) bool {
	sel, ok := e.(*ast.SelectorExpr)
	return ok && sel.Sel.Name == field
}

// lateAddsIn is every late host addition in f.
func lateAddsIn(fset *token.FileSet, name string, f *ast.File) []lateAdd {
	var out []lateAdd
	for _, d := range f.Decls {
		fn, ok := d.(*ast.FuncDecl)
		if !ok || fn.Body == nil || slices.Contains(unionHelpers, fn.Name.Name) || fn.Name.Name == "sealPolicy" {
			continue
		}
		at := func(n ast.Node, union bool) {
			out = append(out, lateAdd{name, fn.Name.Name, fset.Position(n.Pos()).Line, n.Pos(), union})
		}
		ast.Inspect(fn.Body, func(n ast.Node) bool {
			switch n := n.(type) {
			case *ast.CallExpr:
				if id, ok := n.Fun.(*ast.Ident); ok && slices.Contains(unionHelpers, id.Name) {
					at(n, true)
				}
				if isBare(n.Fun, "append") && len(n.Args) > 0 && mentionsField(n.Args[0], "AllowedDomains") {
					at(n, false)
				}
			case *ast.AssignStmt:
				if len(n.Lhs) != len(n.Rhs) {
					return true
				}
				for i, lhs := range n.Lhs {
					call, isCall := n.Rhs[i].(*ast.CallExpr)
					if isField(lhs, "AllowedDomains") && isCall && !isBare(call.Fun, "append") &&
						!isQualified(call.Fun, "slices", "DeleteFunc") && !isQualified(call.Fun, "slices", "Clone") {
						at(n, false)
					}
					// An allowlist taken from a variable, or appended onto another list.
					if id, ok := n.Rhs[i].(*ast.Ident); ok && isField(lhs, "AllowedDomains") && id.Name != "nil" {
						at(n, false)
					}
					if isField(lhs, "AllowedDomains") && isCall && isBare(call.Fun, "append") && len(call.Args) > 0 && !mentionsField(call.Args[0], "AllowedDomains") {
						at(n, false)
					}
					// A whole policy replaced by what a call returns, but for the calls read to keep its hosts.
					if isField(lhs, "Policy") && isCall && !keepsHosts(call) {
						at(n, false)
					}
					if isField(lhs, "AllowAllEgress") && !isBare(n.Rhs[i], "false") && !isBare(n.Rhs[i], "nil") {
						at(n, false)
					}
				}
			}
			return true
		})
	}
	return out
}

// hostKeepingCalls are the methods a whole policy may be replaced by without being a site: each was
// read and returns its policy's hosts unchanged (a copy, or the copy with its inspection corpus restored).
var hostKeepingCalls = []string{"Clone", "restoredOn"}

func keepsHosts(call *ast.CallExpr) bool {
	sel, ok := call.Fun.(*ast.SelectorExpr)
	return ok && slices.Contains(hostKeepingCalls, sel.Sel.Name)
}

// sealCensus is the guard over a parsed package: the late additions it found
// and every violation, as "file:line: what".
type sealCensus struct {
	adds       []lateAdd
	violations []string
	handovers  map[string]bool // the sealedHandovers a sealed path handed its sealed value
}

type callSite struct {
	file, fn string
	pos      token.Pos
}

func runSealCensus(fset *token.FileSet, files map[string]*ast.File) sealCensus {
	c := sealCensus{handovers: map[string]bool{}}
	fail := func(file string, pos token.Pos, format string, args ...any) {
		c.violations = append(c.violations, fmt.Sprintf("%s:%d: %s", file, fset.Position(pos).Line, fmt.Sprintf(format, args...)))
	}
	decls := map[string][]*ast.FuncDecl{}
	declFile := map[*ast.FuncDecl]string{}
	calls := map[string]map[string]bool{}
	callers := map[string][]callSite{}
	top := packageNames(files)
	for _, name := range slices.Sorted(maps.Keys(files)) {
		f := files[name]
		c.adds = append(c.adds, lateAddsIn(fset, name, f)...)
		pkgs := importNames(f)
		for _, d := range f.Decls {
			fn, ok := d.(*ast.FuncDecl)
			if !ok || fn.Body == nil {
				continue
			}
			decls[fn.Name.Name] = append(decls[fn.Name.Name], fn)
			declFile[fn] = name
			if calls[fn.Name.Name] == nil {
				calls[fn.Name.Name] = map[string]bool{}
			}
			ast.Inspect(fn.Body, func(n ast.Node) bool {
				if call, ok := n.(*ast.CallExpr); ok {
					callers[calleeName(call)] = append(callers[calleeName(call)], callSite{name, fn.Name.Name, call.Pos()})
				}
				return true
			})
			// A detached flow (a go statement, goBackground) carries another run, not this policy.
			declared := declaredIn(fn, top)
			ast.Inspect(fn.Body, func(n ast.Node) bool {
				if _, ok := n.(*ast.GoStmt); ok {
					return false
				}
				if call, ok := n.(*ast.CallExpr); ok && !importQualified(call, pkgs, declared) {
					if calleeName(call) == "goBackground" {
						return false
					}
					calls[fn.Name.Name][calleeName(call)] = true
				}
				return true
			})
		}
	}

	widens := map[string]bool{}
	for _, h := range unionHelpers {
		widens[h] = true
	}
	for _, a := range c.adds {
		if _, ok := sealedPaths[a.fn]; !ok && !slices.Contains(clonedSites, a.fn) { // a sealed path's own sites are placed by position, below
			widens[a.fn] = true
		}
	}
	// widenChain is the shortest call chain from name to a late addition, or nil.
	widenChain := func(name string) []string {
		from := map[string]string{name: ""}
		for queue := []string{name}; len(queue) > 0; queue = queue[1:] {
			at := queue[0]
			if widens[at] {
				var chain []string
				for ; at != ""; at = from[at] {
					chain = append([]string{at}, chain...)
				}
				return chain
			}
			for _, callee := range slices.Sorted(maps.Keys(calls[at])) {
				if _, sealed := sealedPaths[callee]; sealed {
					continue // it seals what it dispatches
				}
				if _, ok := from[callee]; !ok {
					from[callee] = at
					queue = append(queue, callee)
				}
			}
		}
		return nil
	}

	sealAt := map[string]token.Pos{}
	for _, path := range slices.Sorted(maps.Keys(sealedPaths)) {
		reassert, sealed := sealedPaths[path].reassert, sealedPaths[path].sealed
		if len(decls[path]) != 1 {
			c.violations = append(c.violations, fmt.Sprintf("sealed path %s: %d declarations, want 1", path, len(decls[path])))
			continue
		}
		fn := decls[path][0]
		file := declFile[fn]
		var seals, reasserts []token.Pos
		ast.Inspect(fn.Body, func(n ast.Node) bool {
			if call, ok := n.(*ast.CallExpr); ok {
				switch calleeName(call) {
				case "sealRunPolicy":
					seals = append(seals, call.Pos())
				case reassert:
					reasserts = append(reasserts, call.Pos())
				}
			}
			return true
		})
		if len(seals) != 1 {
			fail(file, fn.Pos(), "%s calls sealRunPolicy %d times, want once", path, len(seals))
			continue
		}
		seal := seals[0]
		sealAt[path] = seal
		if len(reasserts) == 0 || slices.Min(reasserts) < seal {
			fail(file, seal, "%s calls %s before its seal (or not at all)", path, reassert)
		}
		ast.Inspect(fn.Body, func(n ast.Node) bool {
			// Only a call handed the sealed value can change it.
			if call, ok := n.(*ast.CallExpr); ok && call.Pos() > seal && handsOver(call, sealed) {
				callee, via := calleeName(call), []string{calleeName(call)}
				if slices.Contains(sealedHandovers, callee) {
					c.handovers[callee] = true
					if len(decls[callee]) != 1 {
						fail(file, call.Pos(), "sealed handover %s: %d declarations, want 1", callee, len(decls[callee]))
						return true
					}
					decl := decls[callee][0]
					if widens[callee] {
						fail(file, call.Pos(), "%s can add a host after the seal: sealed handover %s holds a site itself", path, callee)
						return true
					}
					if sel, ok := call.Fun.(*ast.SelectorExpr); ok && mentionsIdent(sel.X, sealed) {
						fail(file, call.Pos(), "sealed handover %s is handed %s as its receiver; the census follows only a parameter", callee, sealed)
						return true
					}
					via = nil
					for i, arg := range call.Args {
						if !mentionsIdent(arg, sealed) {
							continue
						}
						param := paramAt(decl, i)
						if param == "" {
							fail(file, call.Pos(), "sealed handover %s: argument %d holds %s and names no parameter", callee, i, sealed)
							return true
						}
						handed := false
						ast.Inspect(decl.Body, func(m ast.Node) bool {
							if inner, ok := m.(*ast.CallExpr); ok && handsOver(inner, param) {
								via, handed = append(via, calleeName(inner)), true
							}
							return true
						})
						if !handed {
							fail(file, call.Pos(), "sealed handover %s hands its parameter %s to no call; the census cannot follow it", callee, param)
						}
					}
				}
				for _, next := range via {
					if chain := widenChain(next); chain != nil {
						if next != callee {
							chain = append([]string{callee}, chain...)
						}
						fail(file, call.Pos(), "%s can add a host after the seal: %s", path, strings.Join(chain, " -> "))
					}
				}
			}
			return true
		})
		for _, a := range c.adds {
			if a.fn == path && a.pos > seal {
				fail(a.file, a.pos, "%s adds a host after the seal", path)
			}
		}
	}

	// sealedBelow reports whether every call into name comes from after a sealed
	// path's seal, directly or through callers that do.
	var sealedBelow func(string, map[string]bool) bool
	sealedBelow = func(name string, seen map[string]bool) bool {
		if seen[name] {
			return true
		}
		seen[name] = true
		sites := callers[name]
		if len(sites) == 0 {
			return false
		}
		for _, cs := range sites {
			if seal, ok := sealAt[cs.fn]; ok {
				if cs.pos < seal {
					return false
				}
				continue
			}
			if !sealedBelow(cs.fn, seen) {
				return false
			}
		}
		return true
	}
	for _, sink := range proxySinks {
		for _, cs := range callers[sink] {
			if _, ok := sealAt[cs.fn]; ok && cs.pos > sealAt[cs.fn] {
				continue
			}
			if slices.Contains(proxySinks, cs.fn) {
				continue // a sink wrapping another; its own callers are checked as a sink
			}
			if !sealedBelow(cs.fn, map[string]bool{}) {
				fail(cs.file, cs.pos, "%s reaches %s on a path the final seal does not cover", cs.fn, sink)
			}
		}
	}
	return c
}

// plantedSources replaces or adds source files the census reads. It is empty in
// the tree: a revert proof fills it from a file go test -overlay adds, since the
// census reads the disk and an overlay only reaches the compiler.
var plantedSources = map[string]string{}

func parsePackageSources(t *testing.T, dir string) (*token.FileSet, map[string]*ast.File) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	files := map[string]*ast.File{}
	for _, e := range entries {
		name := e.Name()
		if e.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		if _, ok := plantedSources[name]; ok {
			continue
		}
		f, err := parser.ParseFile(fset, name, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		files[name] = f
	}
	for name, src := range plantedSources {
		f, err := parser.ParseFile(fset, name, src, 0)
		if err != nil {
			t.Fatal(err)
		}
		files[name] = f
	}
	if len(files) == 0 {
		t.Fatal("parsed no source files")
	}
	return fset, files
}

func censusOf(adds []lateAdd) map[string]int {
	out := map[string]int{}
	for _, a := range adds {
		out[a.file+" "+a.fn]++
	}
	return out
}

// TestEveryLateHostAdditionIsSealed is the census as a test.
func TestEveryLateHostAdditionIsSealed(t *testing.T) {
	fset, files := parsePackageSources(t, ".")
	c := runSealCensus(fset, files)
	for _, v := range c.violations {
		t.Error(v)
	}
	for _, h := range sealedHandovers {
		if !c.handovers[h] {
			t.Errorf("sealedHandovers lists %s, which no sealed path hands its sealed value after the seal: drop the entry", h)
		}
	}
	got := censusOf(c.adds)
	if !maps.Equal(got, lateAddCensus) {
		var lines []string
		for _, a := range c.adds {
			lines = append(lines, fmt.Sprintf("%s:%d %s", a.file, a.line, a.fn))
		}
		t.Errorf("late host additions = %v, want lateAddCensus %v\nsites:\n%s", got, lateAddCensus, strings.Join(lines, "\n"))
	}
	// The union helpers are most of the census. Fewer seen means the guard went
	// blind to them, not that they went away.
	unions := 0
	for _, a := range c.adds {
		if a.union {
			unions++
		}
	}
	if unions < 21 {
		t.Errorf("the census sees %d union helper calls, want at least the 21 it was written against", unions)
	}
}

// TestSealCensusFiresOnAPlantedSite shows the guard is not satisfied by being
// silent: each planted package is one a late addition could be written as.
func TestSealCensusFiresOnAPlantedSite(t *testing.T) {
	const paths = `package api
func (s *Server) dispatchRun() { s.sealRunPolicy(); s.reassertCeilingDenies(); s.keepRunProxyConfig() }
func (s *Server) reviveRunProxy() { s.sealRunPolicy(); reassertProxyCeiling(); s.storeRunProxyConfig() }
`
	for _, tc := range []struct {
		name, src  string
		violations int
		adds       int
	}{
		{"sealed paths alone pass", ``, 0, 0},
		{"a late addition before the seal passes", `
func (s *Server) build(p *types.RunPolicySpec) { unionAllowedDomains(p, nil) }
func (s *Server) create() { s.build(nil); go s.dispatchRun() }`, 0, 1},
		{"a union on no sealed path's tail is a listed site only", `
func later(p *types.RunPolicySpec) { unionAllowedDomains(p, []string{"evil.example"}) }
func (s *Server) postSeal() { later(nil) }`, 0, 1},
		{"an append to the allowlist is a site", `
func f(p *types.RunPolicySpec) { p.AllowedDomains = append(p.AllowedDomains, "x") }`, 0, 1},
		{"an allowlist from a call is a site, a filter is not", `
func f(p *types.RunPolicySpec) { p.AllowedDomains = widen(p.AllowedDomains); p.AllowedDomains = slices.DeleteFunc(p.AllowedDomains, nil) }`, 0, 1},
		{"an allowlist from a variable is a site, nil is not", `
func f(p *types.RunPolicySpec, wide []string) { p.AllowedDomains = wide; p.AllowedDomains = nil }`, 0, 1},
		{"an allowlist appended onto another list is a site", `
func f(p *types.RunPolicySpec, wide []string) { p.AllowedDomains = append(wide, "x") }`, 0, 1},
		{"a whole policy replaced by a call is a site", `
func f(cfg *proxy.Config) { cfg.Policy = widen(cfg.Policy); cfg.Policy = cfg.Policy.Clone() }`, 0, 1},
		{"allow_all_egress turned on is a site, off is not", `
func f(p *types.RunPolicySpec) { p.AllowAllEgress = true; p.AllowAllEgress = false }`, 0, 1},
		{"an unsealed proxy sink", `
func (s *Server) sideDoor() { s.keepRunProxyConfig() }
func (s *Server) handle() { s.sideDoor() }`, 1, 0},
		{"a sink no one calls is not sealed", `
func (s *Server) orphan() { s.cfg.Runner.CreateSandbox() }`, 1, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fset := token.NewFileSet()
			files := map[string]*ast.File{}
			for name, src := range map[string]string{"paths.go": paths, "planted.go": "package api\n" + tc.src} {
				f, err := parser.ParseFile(fset, name, src, 0)
				if err != nil {
					t.Fatal(err)
				}
				files[name] = f
			}
			c := runSealCensus(fset, files)
			if len(c.violations) != tc.violations || len(c.adds) != tc.adds {
				t.Errorf("violations = %v, adds = %d; want %d violations, %d adds", c.violations, len(c.adds), tc.violations, tc.adds)
			}
		})
	}
	for _, tc := range []struct{ name, dispatch string }{
		{"a union after the seal in a sealed path", `func (s *Server) dispatchRun(policy types.RunPolicySpec) { s.sealRunPolicy(); s.reassertCeilingDenies(); unionAllowedDomains(&policy, nil) }`},
		{"a method on the sealed config that reaches a union after the seal", `func (s *Server) dispatchRun() { s.sealRunPolicy(); s.reassertCeilingDenies() }
func (s *Server) reviveRunProxy(cfg *proxy.Config) { s.sealRunPolicy(); reassertProxyCeiling(); cfg.widen() }
func (c *config) widen() { c.Policy.AllowedDomains = append(c.Policy.AllowedDomains, "x") }`},
		{"a call handed the policy that reaches a union after the seal", `func (s *Server) dispatchRun(policy types.RunPolicySpec) { s.sealRunPolicy(); s.reassertCeilingDenies(); s.widenLate(&policy) }
func (s *Server) widenLate(p *types.RunPolicySpec) { p.AllowedDomains = append(p.AllowedDomains, "x") }`},
		{"a sealed handover whose renamed parameter reaches a union", `func (s *Server) dispatchRun(policy types.RunPolicySpec) { s.sealRunPolicy(); s.reassertCeilingDenies(); s.completeSpecKeepFinal(nil, policy) }
func (s *Server) completeSpecKeepFinal(ctx context.Context, sealed types.RunPolicySpec) { s.mask(ctx); s.widenLate(&sealed) }
func (s *Server) widenLate(p *types.RunPolicySpec) { p.AllowedDomains = append(p.AllowedDomains, "x") }`},
		{"a sealed handover that hands the policy to a widening callee", `func (s *Server) dispatchRun(policy types.RunPolicySpec) { s.sealRunPolicy(); s.reassertCeilingDenies(); s.completeSpecKeepFinal(policy) }
func (s *Server) completeSpecKeepFinal(policy types.RunPolicySpec) { s.mask(policy); s.widenLate(&policy) }
func (s *Server) widenLate(p *types.RunPolicySpec) { unionAllowedDomains(p, []string{"evil.example"}) }`},
		{"a sealed handover that hands its parameter to no call", `func (s *Server) dispatchRun(policy types.RunPolicySpec) { s.sealRunPolicy(); s.reassertCeilingDenies(); s.completeSpecKeepFinal(policy) }
func (s *Server) completeSpecKeepFinal(p types.RunPolicySpec) { kept = p }`},
		{"a sealed handover with a site of its own", `func (s *Server) dispatchRun(policy types.RunPolicySpec) { s.sealRunPolicy(); s.reassertCeilingDenies(); s.completeSpecKeepFinal(&policy) }
func (s *Server) completeSpecKeepFinal(p *types.RunPolicySpec) { p.AllowedDomains = append(p.AllowedDomains, "x"); s.read(p) }`},
		{"a method named like an imported function still reaches a union", `import "github.com/google/uuid"
func (s *Server) dispatchRun(policy types.RunPolicySpec) { s.sealRunPolicy(); s.reassertCeilingDenies(); s.audit(policy) }
func (s *Server) audit(p types.RunPolicySpec) { _ = uuid.New(); s.cfg.New(p) }
func New(p types.RunPolicySpec) { unionAllowedDomains(&p, nil) }`},
		{"a parameter named like an import still reaches a union", `import "github.com/cjohnstoniv/wardyn/internal/store"
func (s *Server) dispatchRun(policy types.RunPolicySpec) { s.sealRunPolicy(); s.reassertCeilingDenies(); s.audit(policy, nil) }
func (s *Server) audit(p types.RunPolicySpec, store *widener) { store.widen(&p) }
func (w *widener) widen(p *types.RunPolicySpec) { unionAllowedDomains(p, nil) }`},
		{"a receiver named like an import still reaches a union", `import "github.com/cjohnstoniv/wardyn/internal/store"
func (s *Server) dispatchRun(policy types.RunPolicySpec) { s.sealRunPolicy(); s.reassertCeilingDenies(); s.w.audit(policy) }
func (store *widener) audit(p types.RunPolicySpec) { store.widen(&p) }
func (w *widener) widen(p *types.RunPolicySpec) { unionAllowedDomains(p, nil) }`},
		{"a local named like an import still reaches a union", `import "github.com/cjohnstoniv/wardyn/internal/types"
func (s *Server) dispatchRun(policy types.RunPolicySpec) { s.sealRunPolicy(); s.reassertCeilingDenies(); s.audit(policy) }
func (s *Server) audit(p types.RunPolicySpec) { if types := s.w; types != nil { types.widen(&p) } }
func (w *widener) widen(p *types.RunPolicySpec) { unionAllowedDomains(p, nil) }`},
		{"a re-assertion before the seal", `func (s *Server) dispatchRun() { s.reassertCeilingDenies(); s.sealRunPolicy() }`},
		{"no seal", `func (s *Server) dispatchRun() { s.reassertCeilingDenies() }`},
		{"no re-assertion", `func (s *Server) dispatchRun() { s.sealRunPolicy() }`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fset := token.NewFileSet()
			src := "package api\n" + tc.dispatch + "\n"
			if !strings.Contains(src, "reviveRunProxy") {
				src += "func (s *Server) reviveRunProxy() { s.sealRunPolicy(); reassertProxyCeiling() }\n"
			}
			f, err := parser.ParseFile(fset, "planted.go", src, 0)
			if err != nil {
				t.Fatal(err)
			}
			if c := runSealCensus(fset, map[string]*ast.File{"planted.go": f}); len(c.violations) == 0 {
				t.Error("the guard reported nothing")
			}
		})
	}
	t.Run("a call qualified by an import is no edge into a same-named function here", func(t *testing.T) {
		const src = `package api
import "github.com/google/uuid"
func (s *Server) dispatchRun(policy types.RunPolicySpec) { s.sealRunPolicy(); s.reassertCeilingDenies(); s.audit(policy) }
func (s *Server) reviveRunProxy() { s.sealRunPolicy(); reassertProxyCeiling() }
func (s *Server) audit(p types.RunPolicySpec) { _ = uuid.New() }
func (s *Server) other(uuid *Server) { uuid.audit(types.RunPolicySpec{}) }
func New(p types.RunPolicySpec) { unionAllowedDomains(&p, nil) }
`
		fset := token.NewFileSet()
		f, err := parser.ParseFile(fset, "planted.go", src, 0)
		if err != nil {
			t.Fatal(err)
		}
		if c := runSealCensus(fset, map[string]*ast.File{"planted.go": f}); len(c.violations) != 0 {
			t.Errorf("violations = %v, want none", c.violations)
		}
	})
}

// dispatchRunCallers is every function that calls dispatchRun, as "file function", and how many
// times. dispatchRun seals its run itself (sealedPaths), so each caller is sealed; a new caller is a
// new way to dispatch a run, so it fails here until it is read and listed.
var dispatchRunCallers = map[string]int{
	"harnesscred_launch.go finishHarnessLoginLaunch": 1,
	"runs_create_launch.go finishCreateRunLaunch":    1,
	"site_config_probe.go runSiteConfigProbe":        1,
	"workspace_run_launch.go dispatchAndSettle":      1,
}

// dispatchRunCallsIn counts the calls of dispatchRun in files by enclosing function.
func dispatchRunCallsIn(files map[string]*ast.File) map[string]int {
	out := map[string]int{}
	for name, f := range files {
		for _, d := range f.Decls {
			fn, ok := d.(*ast.FuncDecl)
			if !ok || fn.Body == nil {
				continue
			}
			ast.Inspect(fn.Body, func(n ast.Node) bool {
				if call, ok := n.(*ast.CallExpr); ok {
					if sel, ok := call.Fun.(*ast.SelectorExpr); ok && sel.Sel.Name == "dispatchRun" {
						out[name+" "+fn.Name.Name]++
					}
				}
				return true
			})
		}
	}
	return out
}

// TestEveryDispatchRunCallerIsSealed: every caller of dispatchRun is listed, and dispatchRun is a
// sealed path, so every run they dispatch is sealed against its outer layers.
func TestEveryDispatchRunCallerIsSealed(t *testing.T) {
	_, files := parsePackageSources(t, ".")
	if got := dispatchRunCallsIn(files); !maps.Equal(got, dispatchRunCallers) {
		t.Errorf("dispatchRun callers = %v, want dispatchRunCallers %v", got, dispatchRunCallers)
	}
	if _, ok := sealedPaths["dispatchRun"]; !ok {
		t.Error("dispatchRun is not a sealed path")
	}
}

// TestDispatchRunCallerCensusFlagsAPlantedTwin: a second dispatch door, a twin of a listed caller,
// is reported.
func TestDispatchRunCallerCensusFlagsAPlantedTwin(t *testing.T) {
	_, files := parsePackageSources(t, ".")
	f, err := parser.ParseFile(token.NewFileSet(), "planted.go", `package api
func (s *Server) finishCreateRunLaunchTwin() { s.dispatchRun(nil, nil, nil, nil) }`, 0)
	if err != nil {
		t.Fatal(err)
	}
	files["planted.go"] = f
	got := dispatchRunCallsIn(files)
	if maps.Equal(got, dispatchRunCallers) || got["planted.go finishCreateRunLaunchTwin"] != 1 {
		t.Errorf("a planted dispatch door went unseen: %v", got)
	}
}

// sealLayerCensus is every function that builds an outer layer of the seal (a sealLayer literal), as
// "file function" and how many it builds: the Wardyn boundary, a restriction and the run owner's own
// walls, each with its fail-closed layer for a read that failed, and the walls' own layer, which the
// owner's walls and the run's wall preset (read from the run, so it has no failed read) both build. A new layer is listed only once the
// withholding, the mint door's pre-read and the run.ceiling.reassert row read it as they read these: the agent
// rules' (agentRulesSealLayers, with its fail-closed layer for a read that failed) are read by all three.
// A restriction's own layer is built by restrictionSealLayer, which restrictionSealLayers alone calls
// beside building the fail-closed one: the same restriction layer, not a new one.
var sealLayerCensus = map[string]int{
	"run_policy_seal.go outerLayers":                   2,
	"governance_restrictions.go restrictionSealLayers": 1,
	"governance_restrictions.go restrictionSealLayer":  1,
	"personal_walls.go personalWallsSealLayer":         1,
	"personal_walls.go wallPresetSealLayer":            1,
	"personal_walls.go wallsSealLayer":                 1,
	"run_agent_rules.go agentRulesSealLayers":          1,
	"runner_walls.go runnerWallsSealLayer":             1,
}

// sealLayersIn is each sealLayer literal in f's functions, as "file function": a typed one, or an
// element of a []sealLayer literal.
func sealLayersIn(name string, f *ast.File) []string {
	var out []string
	for _, d := range f.Decls {
		fn, ok := d.(*ast.FuncDecl)
		if !ok || fn.Body == nil {
			continue
		}
		ast.Inspect(fn.Body, func(n ast.Node) bool {
			lit, ok := n.(*ast.CompositeLit)
			if !ok {
				return true
			}
			if isBare(lit.Type, "sealLayer") {
				out = append(out, name+" "+fn.Name.Name)
			}
			if arr, ok := lit.Type.(*ast.ArrayType); ok && isBare(arr.Elt, "sealLayer") {
				for _, e := range lit.Elts {
					if inner, ok := e.(*ast.CompositeLit); ok && inner.Type == nil {
						out = append(out, name+" "+fn.Name.Name)
					}
				}
			}
			return true
		})
	}
	return out
}

// TestEverySealLayerIsListed is sealLayerCensus as a test.
func TestEverySealLayerIsListed(t *testing.T) {
	_, files := parsePackageSources(t, ".")
	got := map[string]int{}
	for name, f := range files {
		for _, site := range sealLayersIn(name, f) {
			got[site]++
		}
	}
	if !maps.Equal(got, sealLayerCensus) {
		t.Errorf("seal layers = %v, want sealLayerCensus %v", got, sealLayerCensus)
	}
}

// moveImportViolations is the move's import census over files: every call of ImportSandbox or ImportSandboxOn
// outside createMoveDestination, and every ProxyConfig the destination's spec could carry (a ProxyConfig set in
// createMoveDestination or in moveSandboxSpec, the builder whose spec it imports). A moved run's policy comes only
// from the sealed revive that starts it after commit.
func moveImportViolations(fset *token.FileSet, files map[string]*ast.File) []string {
	var out []string
	builders := []string{"createMoveDestination", "moveSandboxSpec"}
	for name, f := range files {
		for _, d := range f.Decls {
			fn, ok := d.(*ast.FuncDecl)
			if !ok || fn.Body == nil {
				continue
			}
			ast.Inspect(fn.Body, func(n ast.Node) bool {
				switch n := n.(type) {
				case *ast.CallExpr:
					if sel, ok := n.Fun.(*ast.SelectorExpr); ok && (sel.Sel.Name == "ImportSandbox" || sel.Sel.Name == "ImportSandboxOn") &&
						fn.Name.Name != "createMoveDestination" {
						out = append(out, fmt.Sprintf("%s %s calls %s", name, fn.Name.Name, sel.Sel.Name))
					}
				case *ast.KeyValueExpr:
					if id, ok := n.Key.(*ast.Ident); ok && id.Name == "ProxyConfig" && slices.Contains(builders, fn.Name.Name) {
						out = append(out, fmt.Sprintf("%s %s sets ProxyConfig at %s", name, fn.Name.Name, fset.Position(n.Pos())))
					}
				case *ast.AssignStmt:
					for _, lhs := range n.Lhs {
						if isField(lhs, "ProxyConfig") && slices.Contains(builders, fn.Name.Name) {
							out = append(out, fmt.Sprintf("%s %s sets ProxyConfig at %s", name, fn.Name.Name, fset.Position(n.Pos())))
						}
					}
				}
				return true
			})
		}
	}
	slices.Sort(out)
	return out
}

// TestMoveImportHandsNoPolicy: createMoveDestination is the only caller of the import, and the spec it imports
// carries no proxy config.
func TestMoveImportHandsNoPolicy(t *testing.T) {
	fset, files := parsePackageSources(t, ".")
	if got := moveImportViolations(fset, files); len(got) != 0 {
		t.Errorf("the move's import hands a policy or has another caller: %v", got)
	}
	var calls int
	for _, d := range files["run_move_dest.go"].Decls {
		if fn, ok := d.(*ast.FuncDecl); ok && fn.Name.Name == "createMoveDestination" {
			ast.Inspect(fn.Body, func(n ast.Node) bool {
				if call, ok := n.(*ast.CallExpr); ok {
					if sel, ok := call.Fun.(*ast.SelectorExpr); ok && (sel.Sel.Name == "ImportSandbox" || sel.Sel.Name == "ImportSandboxOn") {
						calls++
					}
				}
				return true
			})
		}
	}
	if calls == 0 {
		t.Error("createMoveDestination no longer imports: the census reads nothing")
	}
}

// TestMoveImportHandsNoPolicy_Planted: a second importer and a proxy config in the destination's spec are each seen.
func TestMoveImportHandsNoPolicy_Planted(t *testing.T) {
	for name, src := range map[string]string{
		"second caller": `package api
func (s *Server) importTwin() { s.cfg.Runner.(runner.StateImporter).ImportSandbox(nil, spec, set, 0, nil) }`,
		"proxy config in the builder": `package api
func moveSandboxSpec() runner.SandboxSpec { return runner.SandboxSpec{ProxyConfig: cfg} }`,
		"proxy config assigned": `package api
func (s *Server) createMoveDestination() { b.spec.ProxyConfig = cfg }`,
	} {
		fset, files := parsePackageSources(t, ".")
		delete(files, "run_move_dest.go")
		f, err := parser.ParseFile(fset, "planted.go", src, 0)
		if err != nil {
			t.Fatal(err)
		}
		files["planted.go"] = f
		if got := moveImportViolations(fset, files); len(got) != 1 || !strings.HasPrefix(got[0], "planted.go") {
			t.Errorf("%s went unseen: %v", name, got)
		}
	}
}
