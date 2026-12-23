// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"

	"github.com/cjohnstoniv/wardyn/internal/authz"
	"github.com/cjohnstoniv/wardyn/internal/placement"
	"github.com/cjohnstoniv/wardyn/internal/runnerpool"
)

// adoEntraFailureEnumValues is ADOEntraFailure's own closed enum
// (internal/api/ado_entra_store.go), carried through unchanged when the Azure
// DevOps redemption classifies a renewal failure — docs/sdk.md documents it as
// this "carried through unchanged" exception in its own words, and this guard
// hard-codes the same five values so a real gap in reasons.go's coverage
// cannot hide behind that exception.
var adoEntraFailureEnumValues = []string{
	"not_captured", "dead_credential", "consent_required", "interaction_required", "unavailable",
}

// placementAuditOnlyReasons are placement reasons internal/api names only in
// audit rows, never in an HTTP body.
var placementAuditOnlyReasons = map[placement.Reason]bool{placement.ReasonRunnerRevoked: true}

// placementWireReasons derives the placement reasons HTTP handlers publish: every
// placement.Reason* internal/api's non-test files name, plus every reason
// placement.LocalEligibility and its enforcement table refuse with (they reach
// the wire through localEligibilityRefusal), less placementAuditOnlyReasons.
// A reason a handler starts using needs a docs/sdk.md row with no edit here.
func placementWireReasons(t *testing.T) []placement.Reason {
	t.Helper()
	fset := token.NewFileSet()
	parse := func(pattern string) []*ast.File {
		names, err := filepath.Glob(pattern)
		if err != nil || len(names) == 0 {
			t.Fatalf("no files match %s (%v)", pattern, err)
		}
		var files []*ast.File
		for _, name := range names {
			if strings.HasSuffix(name, "_test.go") {
				continue
			}
			f, err := parser.ParseFile(fset, name, nil, parser.SkipObjectResolution)
			if err != nil {
				t.Fatalf("parse %s: %v", name, err)
			}
			files = append(files, f)
		}
		return files
	}
	// The registry's own const names, so an identifier resolves to its value.
	valueOf := map[string]placement.Reason{}
	for _, f := range parse("../placement/reasons.go") {
		for _, d := range f.Decls {
			gd, ok := d.(*ast.GenDecl)
			if !ok || gd.Tok != token.CONST {
				continue
			}
			for _, spec := range gd.Specs {
				vs := spec.(*ast.ValueSpec)
				if lit, ok := vs.Values[0].(*ast.BasicLit); ok && strings.HasPrefix(vs.Names[0].Name, "Reason") {
					valueOf[vs.Names[0].Name] = placement.Reason(strings.Trim(lit.Value, `"`))
				}
			}
		}
	}
	used := map[placement.Reason]bool{}
	note := func(name string) {
		if reason, ok := valueOf[name]; ok {
			used[reason] = true
		}
	}
	for _, f := range parse("*.go") {
		ast.Inspect(f, func(n ast.Node) bool {
			if sel, ok := n.(*ast.SelectorExpr); ok {
				if pkg, ok := sel.X.(*ast.Ident); ok && pkg.Name == "placement" {
					note(sel.Sel.Name)
				}
			}
			return true
		})
	}
	for _, file := range []string{"eligibility.go", "enforce.go", "managed_device.go"} {
		for _, f := range parse("../placement/" + file) {
			ast.Inspect(f, func(n ast.Node) bool {
				if call, ok := n.(*ast.CallExpr); ok && len(call.Args) > 0 {
					if fn, ok := call.Fun.(*ast.Ident); ok && fn.Name == "refuse" {
						if arg, ok := call.Args[0].(*ast.Ident); ok {
							note(arg.Name)
						}
					}
				}
				return true
			})
		}
	}
	// The reason a classification row carries is the one its refusal publishes.
	for _, f := range parse("../placement/classify.go") {
		ast.Inspect(f, func(n ast.Node) bool {
			if kv, ok := n.(*ast.KeyValueExpr); ok {
				if key, ok := kv.Key.(*ast.Ident); ok && key.Name == "Reason" {
					if val, ok := kv.Value.(*ast.Ident); ok {
						note(val.Name)
					}
				}
			}
			return true
		})
	}
	var out []placement.Reason
	for reason := range used {
		if !placementAuditOnlyReasons[reason] {
			out = append(out, reason)
		}
	}
	if len(out) < 8 {
		t.Fatalf("derived only %d placement wire reason(s) %v — the scan broke, not the handlers", len(out), out)
	}
	return out
}

// runnerPoolWireReasons lists the runner pool reasons published by HTTP handlers
// today. Keep their values in runnerpool. ReasonRunTypeMissing is left out: it is described in
// prose, not in the table's reason column.
var runnerPoolWireReasons = []runnerpool.Reason{
	runnerpool.ReasonInvalid,
	runnerpool.ReasonRequired,
	runnerpool.ReasonDefaultUnavailable,
	runnerpool.ReasonRunTypeNotAllowed,
	runnerpool.ReasonBarrierNotAllowed,
	runnerpool.ReasonNotFound,
	runnerpool.ReasonUnavailable,
	runnerpool.ReasonStale,
	runnerpool.ReasonNoEligibleMember,
	runnerpool.ReasonMemberMismatch,
	runnerpool.ReasonPoolsUnavailable,
	runnerpool.ReasonQueueFull,
	runnerpool.ReasonFull,
}

// documentedDuplicateReasonValues lists wire values TWO OR MORE reasons.go
// consts are deliberately declared to share (#656 slice 2 review round F4):
// #656's own rule is "one reason per cause", so a shared value is only
// legitimate when it is the SAME cause reached two ways — never a name
// added here to silence the guard. Empty today: no such pair exists yet.
var documentedDuplicateReasonValues = map[string]bool{}

// authzWireReasons returns every registered authz.Reason whose Effect
// actually reaches the wire — everything except EffectHidden, whose whole
// point is to answer byte-identical to a missing row and so is never itself
// a wire value; s.refuse's AsIf is what a Hidden decision actually sends.
// s.refuse writes d.Reason/d.WireReason on every OTHER effect, so every one
// of those names is as wire-visible as a reasons.go literal, and
// TestReasonDocsMatchReasonsGo must see it as one.
func authzWireReasons(t *testing.T) map[string]bool {
	t.Helper()
	out := map[string]bool{}
	for _, r := range authz.Reasons() {
		ref, ok := authz.Lookup(r)
		if !ok {
			t.Fatalf("authz.Reasons() returned %q, which authz.Lookup does not know — registry inconsistency", r)
		}
		if ref.Effect == authz.EffectHidden {
			continue
		}
		out[string(r)] = true
	}
	if len(out) < 20 {
		t.Fatalf("parsed only %d non-Hidden authz reason(s) — the registry shrank, or this guard broke", len(out))
	}
	return out
}

// TestReasonDocsMatchReasonsGo (#656 M2) parses docs/sdk.md's Reason table,
// internal/api's reasons*.go files (reasonsGoFiles), and authz's own registry, and requires
// the FIRST to be a superset of the union of the other two (every wire value
// documented), modulo ADOEntraFailure's own documented exception. This is the
// guard the FINAL review on PR #1299 asked for: without it, renaming a
// PUBLISHED wire value (a breaking change for any caller matching on it)
// passes every other test in the package. Also reads authz.Reasons(): a
// value that only ever reaches the wire through authz's registry (s.refuse)
// is just as published as one in reasons.go, and was invisible to this guard
// before authzWireReasons was added.
func TestReasonDocsMatchReasonsGo(t *testing.T) {
	docBytes, err := os.ReadFile("../../docs/sdk.md")
	if err != nil {
		t.Fatalf("read docs/sdk.md: %v", err)
	}
	doc := string(docBytes)
	start := strings.Index(doc, "| Reason | Meaning |")
	if start < 0 {
		t.Fatal(`docs/sdk.md has no "| Reason | Meaning |" table header — this guard reads the Reason table by that anchor`)
	}
	end := strings.Index(doc[start:], "\n## ")
	if end < 0 {
		t.Fatal("could not find the end of the Reason table (next \"## \" heading)")
	}
	table := doc[start : start+end]

	code := regexp.MustCompile("`([a-z][a-z0-9_]*)`")
	docReasons := map[string]bool{}
	for _, line := range strings.Split(table, "\n") {
		if !strings.HasPrefix(line, "|") || strings.HasPrefix(line, "|---") || strings.HasPrefix(line, "| Reason") {
			continue
		}
		// The first pipe-delimited cell is the reason-code column; the second
		// (the meaning/prose) can itself contain backtick-quoted Go/route
		// identifiers that are NOT reason codes, so only the first cell counts.
		cells := strings.SplitN(line, "|", 3)
		if len(cells) < 2 {
			continue
		}
		for _, m := range code.FindAllStringSubmatch(cells[1], -1) {
			docReasons[m[1]] = true
		}
	}
	if len(docReasons) < 50 {
		t.Fatalf("parsed only %d reason(s) from docs/sdk.md — the table anchor or parser broke, not reasons.go", len(docReasons))
	}

	// Any string-literal const in this file counts, not only ones named
	// reasonXxx: driveRefusal*/driveUnavailable* (#656 slice 2 review round)
	// moved here BECAUSE this guard only reads this one file, and a naming
	// prefix is not what makes a value wire-visible. go/parser, not a regex
	// anchored on "^\s*name = ..." (#656 slice 3 review round): that regex
	// assumed every spec sat on its own line inside a `const ( ... )` block,
	// so a single-line `const x = "…"` — legal Go, invisible to a line-anchored
	// pattern that never expects the "const" keyword before the name — escaped
	// both this check and the duplicate-value one below. driveRefusalConstants
	// (user_drives_run_test.go) already parses this same file this way.
	goReasons, namesByValue := reasonsGoConstValues(t)
	if len(goReasons) < 50 {
		t.Fatalf("parsed only %d reason(s) from reasons.go — the parser broke, not the const block", len(goReasons))
	}

	// #656 slice 2 review round F4: no two consts may share a wire value
	// unless the pair is explicitly documented above — #656's own rule is
	// one reason per cause, so an undocumented shared value is either a
	// copy-paste accident or two causes silently collapsed into one.
	var undocumentedDuplicates []string
	for value, names := range namesByValue {
		if len(names) > 1 && !documentedDuplicateReasonValues[value] {
			sort.Strings(names)
			undocumentedDuplicates = append(undocumentedDuplicates, value+" "+strings.Join(names, "="))
		}
	}
	sort.Strings(undocumentedDuplicates)
	if len(undocumentedDuplicates) > 0 {
		t.Errorf("reasons.go declares the same wire value under more than one const name, with no "+
			"documentedDuplicateReasonValues entry: %v", undocumentedDuplicates)
	}

	authzReasons := authzWireReasons(t)

	// docReasons must equal goReasons ∪ authzReasons ∪ the ADO enum exception,
	// exactly, plus published placement enum members — one required doc table.
	want := map[string]bool{}
	for k := range goReasons {
		want[k] = true
	}
	for k := range authzReasons {
		want[k] = true
	}
	for _, reason := range placementWireReasons(t) {
		if !reason.Valid() {
			t.Fatalf("published placement reason %q is outside its registry", reason)
		}
		want[string(reason)] = true
	}
	for _, reason := range runnerPoolWireReasons {
		if !reason.Valid() {
			t.Fatalf("published runner pool reason %q is outside its registry", reason)
		}
		want[string(reason)] = true
	}
	for _, v := range adoEntraFailureEnumValues {
		want[v] = true
	}

	var missingFromDocs, missingFromGo []string
	for k := range want {
		if !docReasons[k] {
			missingFromDocs = append(missingFromDocs, k)
		}
	}
	for k := range docReasons {
		if !want[k] {
			missingFromGo = append(missingFromGo, k)
		}
	}
	sort.Strings(missingFromDocs)
	sort.Strings(missingFromGo)
	if len(missingFromDocs) > 0 {
		t.Errorf("wire reason(s) (API, authz, or published placement registry) with no docs/sdk.md row: %v", missingFromDocs)
	}
	if len(missingFromGo) > 0 {
		t.Errorf("docs/sdk.md values with no source (not reasons.go, not authz.Reasons(), published placement reasons, or the ADOEntraFailure exception): %v", missingFromGo)
	}
}

// reasonWireValueShape is a wire reason's own shape: lowercase snake_case,
// the same shape docs/sdk.md's table anchors on. reasons.go declares other
// string consts too (HTTP header names, capability kinds); this filters to
// the ones that look like a reason without needing every const to say so by
// name.
var reasonWireValueShape = regexp.MustCompile(`^[a-z][a-z0-9_]*$`)

// reasonsGoFiles is every file the closed set is declared in. reasons.go's header comment explains the split: #656
// slice 3 pushed reasons.go past scripts/check-file-size.sh's 1000-line gate, so reasons_routes.go continues it,
// and reasons_revive.go (the revive block) and reasons_auth_doors.go (the auth door blocks) hold what moved out of reasons_routes.go for the same reason. The others keep
// one surface's reasons beside its code: reasons_governance.go the run-context reasons, reasons_kept_machine.go the
// kept-machine ones, reasons_desktop_review.go the reviewed-download ones, reasons_policies.go those of
// /api/v1/policies, reasons_service_grant.go the model provider service grant ones and reasons_portal_exchange.go
// reasons_portal_registration.go and reasons_portal_lifecycle.go the issuer portal ones, reasons_agent_rules.go those of /api/v1/agent-rules, reasons_machine_kinds.go the machine-kind denial one, reasons_inbound.go the inbound federation ones, reasons_previews.go the run preview ones, reasons_member_team_drives.go those of a person's own team drive, reasons_drive_seed.go those of filling a drive from a repository, reasons_local_window.go those of a local window onto a Linux VM run, reasons_snapshot.go the machine snapshot ones, reasons_org_sites.go the organisation site ones, and reasons_winvm.go the Windows VM ones. reasons_walls.go holds the Walls view's reasons, reasons_run_pause.go a run's pause and Resume ones, and reasons_provider_models.go the model pick one, and reasons_otlp.go those of a traced run's own span export. reasons_guest_sensor.go holds the in-guest kernel sensor doors' reasons. reasons_agent_config.go the one of a run's agent config from a drive. reasons_kernel_enforce.go those of kernel.enforce, and reasons_recording_output.go the recording_output one. reasons_run_pool_member.go the one of a resume or revive of a run whose runner left its pool. Every reader of the whole set (this guard, and the
// coverage guard in reason_coverage_guard_test.go) reads this list, so a file left off it hides its values from
// both.
var reasonsGoFiles = []string{"reasons.go", "reasons_routes.go", "reasons_auth_doors.go", "reasons_revive.go", "reasons_governance.go", "reasons_kept_machine.go", "reasons_desktop_review.go", "reasons_policies.go", "reasons_service_grant.go", "reasons_portal_exchange.go", "reasons_portal_registration.go", "reasons_portal_lifecycle.go", "reasons_walls.go", "reasons_site_features.go", "reasons_ssh_ticket.go", "reasons_machine_kinds.go", "reasons_agent_rules.go", "reasons_inbound.go", "reasons_previews.go", "reasons_local_window.go", "reasons_member_team_drives.go", "reasons_drive_seed.go", "reasons_snapshot.go", "reasons_org_sites.go", "reasons_mcp_sandbox.go", "reasons_run_schedules.go", "reasons_local_folders.go", "reasons_component_request_rules.go", "reasons_token_recover.go", "reasons_run_move.go", "reasons_winvm.go", "reasons_inner_walls.go", "reasons_list_sources.go", "reasons_run_pause.go", "reasons_drive_places.go", "reasons_provider_models.go", "reasons_guest_sensor.go", "reasons_otlp.go", "reasons_agent_config.go", "reasons_kernel_enforce.go", "reasons_recording_output.go", "reasons_run_pool_member.go", "reasons_approval_notify_send.go", "reasons_child_runs.go", "reasons_service_sponsors.go"}

// reasonsGoConstValues parses every top-level const's string-literal value in
// reasonsGoFiles via go/parser rather than a line-anchored regex, so a
// single-line `const x = "…"` (legal Go outside a `const ( ... )` block) is
// seen exactly like one declared inside one. Returns the set of values, and
// every const name declared under each value (so the duplicate-value check
// above can name the collision).
func reasonsGoConstValues(t *testing.T) (values map[string]bool, namesByValue map[string][]string) {
	t.Helper()
	values, namesByValue = map[string]bool{}, map[string][]string{}
	for _, filename := range reasonsGoFiles {
		f, err := parser.ParseFile(token.NewFileSet(), filename, nil, parser.SkipObjectResolution)
		if err != nil {
			t.Fatalf("parse %s: %v", filename, err)
		}
		for _, d := range f.Decls {
			gd, ok := d.(*ast.GenDecl)
			if !ok || gd.Tok != token.CONST {
				continue
			}
			for _, spec := range gd.Specs {
				vs, ok := spec.(*ast.ValueSpec)
				if !ok {
					continue
				}
				for i, name := range vs.Names {
					if i >= len(vs.Values) {
						continue
					}
					lit, ok := vs.Values[i].(*ast.BasicLit)
					if !ok || lit.Kind != token.STRING {
						continue
					}
					value := strings.Trim(lit.Value, `"`)
					if !reasonWireValueShape.MatchString(value) {
						continue
					}
					values[value] = true
					namesByValue[value] = append(namesByValue[value], name.Name)
				}
			}
		}
	}
	return values, namesByValue
}
