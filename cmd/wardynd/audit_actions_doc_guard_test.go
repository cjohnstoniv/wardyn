// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
)

// symbolCitation is what a citation in docs/AUDIT-ACTIONS.md looks like now: a
// path ending .go or .md, a "#", and the SYMBOL the claim is about — a
// top-level func (`resolveRunUpstreamProxy`), a method spelled
// `Type.Method` (`Server.reconcileOrphanedSandbox`), a package-level
// const/var/type, or, for a markdown file, the GitHub slug of the heading whose
// section carries the claim. Several symbols in one file are comma-separated,
// the way the old form comma-separated its line numbers.
//
// This replaced a line-anchored form, and the replacement is the whole point of
// the shape. The old citations were checked at a window of ZERO — a citation had
// to name the exact line carrying the action literal — which made the required
// build check a hostage of every insertion anywhere above any of 209 cited
// lines: a one-line comment added at the top of a heavily-cited file reddened a
// gate that had nothing to do with the change, and the repair was to re-point
// citations by hand in the same PR. Meanwhile the tree's own rule for Go
// comments and for threatmodel/ (TestCommentsCiteSymbolsNotLineNumbers,
// TestSecurityDocsCiteSymbolsNotLineNumbers) BANS pinning a claim to a line
// number, for the reason a refactor proves every time: a symbol name survives a
// move, a line number does not. This table was the one place in the tree that
// mandated the banned shape. It no longer does.
//
// What the gate loses, stated plainly: the claim weakens from "this exact LINE
// emits this action" to "this SYMBOL emits this action". What it keeps is the
// part that was load-bearing — the literal must appear INSIDE the cited
// symbol's own body, never merely somewhere in the file — so a citation that
// has drifted onto the wrong function still fails, which is the drift that
// actually happened (see the ssh.authenticate/authz.denied repairs this guard's
// line-anchored ancestor made). What it stops punishing is an edit that moved
// the symbol without changing it.
var symbolCitation = regexp.MustCompile(`^([A-Za-z0-9_./-]+\.(?:go|md))#([A-Za-z0-9_.-]+(?:,[A-Za-z0-9_.-]+)*)$`)

// backtickSpan pulls every `...`-quoted token out of one table row, in order.
var backtickSpan = regexp.MustCompile("`([^`]+)`")

// barePathCitation is the SAME claim with the "#symbol" left off — "this action is
// emitted in this file" — and it was invisible to this guard once. The suffix
// above is REQUIRED, so a backtick span holding a bare path matched nothing,
// cellCitations stayed empty and the whole row was `continue`d past: it counted
// in neither the rows nor the citations the guard reports, so a doc where EVERY
// citation lost its suffix would pass while claiming to check citations.
// Twenty-one rows cite this way today, 34 citations in all, and one had
// already rotted.
//
// It is checked in the only way a symbol-less citation can be: the file must
// EXIST, and the row's action literal (or one of that cell's other cited
// symbols) must appear SOMEWHERE in it — no symbol scoping, because there is no
// symbol to scope to. Weaker than the symbol-checked path by construction, and
// still the difference between "resolved" and "never looked at". A migration
// (.sql) is cited this way only: an action a migration writes has no Go symbol
// at all, and the migration file is the whole of its emit site.
var barePathCitation = regexp.MustCompile(`^[A-Za-z0-9_./-]+\.(?:go|md|sql)$`)

// auditReasonsHeading opens an action's reasons table in docs/AUDIT-ACTIONS.md:
// a row whose reason list is long keeps a short When cell and moves the list to
// a `Reason | When` table under "### <action> reasons".
var auditReasonsHeading = regexp.MustCompile(`^### (\S+) reasons$`)

// foldAuditReasonTables returns lines with every action's reasons table folded
// back into that action's row: each table row's When text is appended to the
// row's own When cell, and the table's header, separator and rows are blanked.
// Line numbers do not move, so a guard that reads a row, or an anchor pooled
// across the row's When cell, reads what it read when the list sat in the cell.
// A reasons heading with no row, no table or an empty table fails the test: a
// guard must not pass because the list it checks went missing.
func foldAuditReasonTables(t *testing.T, lines []string) []string {
	t.Helper()
	out := append([]string(nil), lines...)
	rowAt := map[string]int{}
	for i, l := range lines {
		if m := auditActionRow.FindStringSubmatch(strings.TrimSpace(l)); m != nil {
			if _, seen := rowAt[m[1]]; !seen {
				rowAt[m[1]] = i
			}
		}
	}
	for i, l := range lines {
		m := auditReasonsHeading.FindStringSubmatch(l)
		if m == nil {
			continue
		}
		action := m[1]
		ri, ok := rowAt[action]
		if !ok {
			t.Fatalf("docs/AUDIT-ACTIONS.md:%d: %q has a reasons table but no `%s` row", i+1, l, action)
		}
		j := i + 1
		for j < len(lines) && strings.TrimSpace(lines[j]) == "" {
			j++
		}
		var whens []string
		for ; j < len(lines) && strings.HasPrefix(lines[j], "|"); j++ {
			cells := strings.Split(lines[j], "|")
			out[j] = ""
			if strings.HasPrefix(lines[j], "| Reason |") || strings.HasPrefix(lines[j], "|---") {
				continue
			}
			if len(cells) != 4 {
				t.Fatalf("docs/AUDIT-ACTIONS.md:%d: a reasons row has %d cells, want Reason | When (a pipe in a cell would hide the rest of it from these guards)", j+1, len(cells)-2)
			}
			whens = append(whens, strings.TrimSpace(cells[2]))
		}
		if len(whens) == 0 {
			t.Fatalf("docs/AUDIT-ACTIONS.md:%d: %q has no reasons rows", i+1, l)
		}
		cells := strings.Split(out[ri], "|")
		cells[2] += " " + strings.Join(whens, " ") + " "
		out[ri] = strings.Join(cells, "|")
	}
	return out
}

// constNamesFor inverts the tree's package-level string constants: action value
// -> the names that hold it. An emit whose action arrives as a named constant
// (`ruleSourceGit`, `ruleSourcePATDenied`) spells nothing of the action at the
// emit site, so "the literal is in the body" would be false for a perfectly
// honest citation. The constant standing in for it is the same claim.
func constNamesFor(tr auditTree) map[string][]string {
	byValue := map[string][]string{}
	for name, values := range tr.consts {
		for _, v := range values {
			byValue[v] = append(byValue[v], name)
		}
	}
	return byValue
}

// TestAuditActionsDocCitationsAreLive parses every table row of
// docs/AUDIT-ACTIONS.md, extracts each backtick `file#symbol` citation the row
// makes, resolves the symbol with go/parser (or, in a markdown file, by heading
// slug), and asserts the row's action literal — or a constant holding it, or
// another backtick-quoted symbol from the SAME CELL as the citation, the
// (`symbolName`, `file.go#Symbol`) shape several rows use for a helper the
// action literal itself never appears next to — occurs INSIDE that symbol's
// body.
//
// Inside the body, not anywhere in the file, is the whole of what makes this a
// check rather than a formality: "some function in runs_dispatch.go emits
// run.dispatch" is true of the file no matter which function the citation
// names, and a citation that survives naming the wrong function is a citation
// nobody can use.
//
// An anchor that merely repeats the cited symbol's own name is NOT evidence —
// resolving the citation already proved that symbol exists — so it is dropped
// from the anchor set before the body is searched. Otherwise every
// (`fooHelper`, `pkg/f.go#fooHelper`) row would satisfy itself.
//
// Anchors are scoped to the citation's OWN table cell, not the whole row: the
// Data-fields cell's `dropped`/`host`/`reason`-style field names are common
// enough English words that pooling them across the whole row let a genuinely
// stale Where-cell citation hide behind an unrelated coincidental match (an
// early version of this guard missed `authz.denied`'s stale citation into
// docs/OPERATIONS.md this exact way, because `reason` — one of ITS Data
// fields — happened to also appear near the wrong line the citation had
// drifted to).
//
// This closes the gap the doc's own header names ("There is no CI check
// tying this file to the source... a new action can go undocumented — that
// is a known gap"): a citation rots silently the moment the symbol it names
// stops emitting the action, and nothing before this caught it (an
// integration verify caught 22 such instances by hand).
func TestAuditActionsDocCitationsAreLive(t *testing.T) {
	root := repoRoot(t)
	raw, err := os.ReadFile(filepath.Join(root, "docs", "AUDIT-ACTIONS.md"))
	if err != nil {
		t.Fatalf("read docs/AUDIT-ACTIONS.md: %v", err)
	}
	docLines := foldAuditReasonTables(t, strings.Split(string(raw), "\n"))
	constHolders := constNamesFor(parseAuditTree(t, root))

	// citedSource is one cited file's parse, cached by path: the whole text (for
	// the plain-literal / anchor substring checks, which have no vacuous-prefix
	// problem), the per-symbol body text, and the per-symbol / whole-file
	// emitting-position string literals a wildcard row's prefix is checked
	// against (see stringLiteralsExcludingReaders).
	type citedSource struct {
		text         string
		bodies       map[string]string
		literals     map[string][]string
		fileLiterals []string
	}
	cache := map[string]citedSource{}
	load := func(rel string) (citedSource, error) {
		if s, ok := cache[rel]; ok {
			return s, nil
		}
		b, rerr := os.ReadFile(filepath.Join(root, rel))
		if rerr != nil {
			return citedSource{}, rerr
		}
		bodies, literals, fileLiterals, perr := citedSymbolBodies(rel, b)
		if perr != nil {
			return citedSource{}, fmt.Errorf("parse %s: %w", rel, perr)
		}
		s := citedSource{text: string(b), bodies: bodies, literals: literals, fileLiterals: fileLiterals}
		cache[rel] = s
		return s, nil
	}
	// hasEmittedPrefix reports whether any of vals — a symbol's or a file's
	// emitting-position string literals — starts with prefix. The ONLY check a
	// wildcard row's prefix gets: never a raw substring scan of the source text,
	// which a quoted prefix sitting in a comment or a reader's comparison
	// operand would also satisfy (see stringLiteralsExcludingReaders's doc).
	hasEmittedPrefix := func(vals []string, prefix string) bool {
		for _, v := range vals {
			if strings.HasPrefix(v, prefix) {
				return true
			}
		}
		return false
	}
	// wildcardMatches is the one place a wildcard row's prefix gets checked. Go
	// source: literals only (hasEmittedPrefix), never text. Markdown: markdown has
	// no Go tokens to walk (citedSymbolBodies returns nil literals for a .md
	// path), so a quoted prefix in the section's own prose is the only signal
	// available — the same raw-substring check every OTHER citation kind still
	// uses, and there is no false-positive risk symmetric to the Go case because
	// there is no "emit" for a comment to be confused with in prose.
	wildcardMatches := func(path string, text string, literals []string, prefix string) bool {
		if strings.HasSuffix(path, ".md") {
			return strings.Contains(text, `"`+prefix)
		}
		return hasEmittedPrefix(literals, prefix)
	}

	rowsChecked, citationsChecked := 0, 0
	for i, line := range docLines {
		if !strings.HasPrefix(strings.TrimSpace(line), "|") {
			continue // only table rows carry citations; prose is out of scope
		}
		cells := strings.Split(line, "|")
		// The row's FIRST cell carrying a backtick span is always
		// `action.literal` — every real data row leads with it; header
		// ("Action") and separator ("---") rows carry no backticks at all, so
		// they never set an action literal and are skipped below.
		var actionLiteral string
		for _, cell := range cells {
			if m := backtickSpan.FindStringSubmatch(cell); m != nil {
				actionLiteral = m[1]
				break
			}
		}
		if actionLiteral == "" {
			continue
		}
		docLineNo := i + 1
		// A "kind.*" wildcard action (llm.scan.*, egress.*) is never the literal
		// string on the wire — the real Action is "kind."+suffix — so match the
		// prefix, not the asterisk.
		prefix := strings.TrimSuffix(actionLiteral, "*")
		// The bare prefix ("egress.") is also the Go package qualifier, and a raw
		// substring scan of the source text is satisfied by a mere MENTION of the
		// package — a comment saying "forging egress./..." passed with no emit
		// anywhere nearby, and so did a plain != comparison reading the action
		// rather than emitting it (the docs/AUDIT-ACTIONS.md `egress.*` row
		// re-pointed, in a scratch copy, at Server.handleGroundtruthEvents and at
		// Server.handleObservedEgress in turn — both passed vacuously). A wildcard
		// row is therefore never checked with strings.Contains at all: only
		// hasEmittedPrefix, against the cited symbol's actual emitting-position
		// string literals.
		wildcard := strings.HasSuffix(actionLiteral, "*")
		// The names any constant holding this action goes by, so an emit that
		// passes `ruleSourcePrivateIP` counts as spelling builtin:private-ip.
		holders := constHolders[prefix]

		rowHasCitation := false
		for _, cell := range cells {
			spans := backtickSpan.FindAllStringSubmatch(cell, -1)
			if len(spans) == 0 {
				continue
			}
			var cellAnchors []string
			var cellCitations [][2]string // {path, symbolSpec}
			var cellBarePaths []string
			for _, sp := range spans {
				switch {
				case symbolCitation.MatchString(sp[1]):
					m := symbolCitation.FindStringSubmatch(sp[1])
					cellCitations = append(cellCitations, [2]string{m[1], m[2]})
				case barePathCitation.MatchString(sp[1]):
					cellBarePaths = append(cellBarePaths, sp[1])
					// ALSO an anchor: a bare path names a file, and the
					// symbol-checked branch already treats a path-shaped anchor
					// as a resolvable name rather than a symbol.
					cellAnchors = append(cellAnchors, sp[1])
				default:
					cellAnchors = append(cellAnchors, sp[1])
				}
			}
			// An anchor that just re-states a cited symbol proves nothing the
			// resolution has not already proved. Drop it (and its bare tail,
			// since `Server.foo` is cited and written `foo` in prose).
			cited := map[string]bool{}
			for _, c := range cellCitations {
				for _, sym := range strings.Split(c[1], ",") {
					cited[sym] = true
					if idx := strings.LastIndex(sym, "."); idx >= 0 {
						cited[sym[idx+1:]] = true
					}
				}
			}
			evidence := cellAnchors[:0:0]
			for _, a := range cellAnchors {
				if !cited[a] {
					evidence = append(evidence, a)
				}
			}

			for _, path := range cellBarePaths {
				rowHasCitation = true
				citationsChecked++
				src, gerr := load(path)
				if gerr != nil {
					t.Errorf("docs/AUDIT-ACTIONS.md:%d: row %q cites %s, but %s could not be read: %v",
						docLineNo, actionLiteral, path, path, gerr)
					continue
				}
				body := src.text
				matched := strings.Contains(body, prefix)
				if wildcard {
					matched = wildcardMatches(path, body, src.fileLiterals, prefix)
				}
				if matched {
					continue
				}
				found := false
				for _, a := range evidence {
					if a != path && strings.Contains(body, a) {
						found = true
						break
					}
				}
				if !found {
					t.Errorf("docs/AUDIT-ACTIONS.md:%d: row %q cites %s (no symbol), but neither the action literal %q "+
						"nor any of that cell's other cited symbols %v appear ANYWHERE in it — the citation has rotted "+
						"(re-point it at the real emit site, and name the symbol)",
						docLineNo, actionLiteral, path, actionLiteral, evidence)
				}
			}
			if len(cellCitations) == 0 {
				continue
			}
			rowHasCitation = true

			for _, c := range cellCitations {
				path, spec := c[0], c[1]
				src, gerr := load(path)
				if gerr != nil {
					t.Errorf("docs/AUDIT-ACTIONS.md:%d: row %q cites %s#%s, but %s could not be read: %v",
						docLineNo, actionLiteral, path, spec, path, gerr)
					continue
				}
				for _, sym := range strings.Split(spec, ",") {
					citationsChecked++
					body, ok := src.bodies[sym]
					if !ok {
						t.Errorf("docs/AUDIT-ACTIONS.md:%d: row %q cites %s#%s, but %s declares no such top-level "+
							"symbol — a method is cited as Type.Method; re-point the citation at the symbol that "+
							"emits the action now",
							docLineNo, actionLiteral, path, sym, path)
						continue
					}
					matched := strings.Contains(body, prefix)
					if wildcard {
						matched = wildcardMatches(path, body, src.literals[sym], prefix)
					}
					if matched {
						continue
					}
					found := false
					for _, h := range holders {
						if strings.Contains(body, h) {
							found = true
							break
						}
					}
					for _, a := range evidence {
						if found {
							break
						}
						if strings.Contains(body, a) {
							found = true
							break
						}
						// A dotted anchor (`egress.Decision`) is written
						// package-qualified in the doc's prose, but a symbol
						// defined IN that package never repeats its own
						// package name at the definition site — so the bare
						// tail after the last "." is accepted too.
						//
						// A file-path anchor (`docs/ENV.md`, `internal/foo/bar.go`)
						// is not a dotted symbol -- its "tail after the last dot" is
						// just an extension ("md", "go"), which matches almost any
						// body and would let a drifted citation on a file-path
						// anchor evade the guard entirely. Skip the bare-tail
						// fallback for anything that looks like a path.
						if strings.Contains(a, "/") || strings.HasSuffix(a, ".go") || strings.HasSuffix(a, ".md") {
							continue
						}
						if idx := strings.LastIndex(a, "."); idx >= 0 && strings.Contains(body, a[idx+1:]) {
							found = true
						}
					}
					if found {
						continue
					}
					t.Errorf("docs/AUDIT-ACTIONS.md:%d: row %q cites %s#%s, but neither the action literal %q, "+
						"nor a constant holding it %v, nor any of that cell's other cited symbols %v appears "+
						"inside that symbol's own body — the citation names a symbol that does not emit this "+
						"action (re-point it at the one that does)",
						docLineNo, actionLiteral, path, sym, actionLiteral, holders, evidence)
				}
			}
		}
		if rowHasCitation {
			rowsChecked++
		}
	}
	if rowsChecked == 0 {
		t.Fatal("checked 0 rows with a file#symbol citation — the parser or the doc's table shape changed")
	}
	// Guard the guard: 251 citations resolve today — 217 through a symbol (210
	// of them on the action literal itself inside that symbol's body, 3 on a
	// constant holding it, 4 on a cell anchor) and 34 through a bare path. A
	// floor far below that, and
	// far above zero, catches a doc whose citation shape drifted out from under
	// the matcher (which is how a guard comes to pass on nothing) without making
	// the deliberate deletion of a row's citation a test failure.
	if citationsChecked < 150 {
		t.Fatalf("resolved only %d citations across %d rows — the citation shape changed; teach the guard the new one rather than letting it pass on nearly nothing",
			citationsChecked, rowsChecked)
	}
	t.Logf("checked %d citations across %d rows", citationsChecked, rowsChecked)
}

// TestAuditActionsDocCitesSymbolsNotLineNumbers holds docs/AUDIT-ACTIONS.md to
// the rule its neighbours already enforce on Go comments, threatmodel/*.md and
// docs/USERS.md (TestCommentsCiteSymbolsNotLineNumbers,
// TestSecurityDocsCiteSymbolsNotLineNumbers,
// TestMembersDocCitesSymbolsNotLineNumbers): a claim about code is pinned to a
// SYMBOL, never to a line number.
//
// This table was the one place in the tree that mandated the shape the rest of
// the tree bans, and the contradiction had a cost the ban was written to avoid:
// every insertion above a cited line reddened the required build check. The
// citation form is now `file#symbol`, so the ban applies here too — and this is
// the test that stops the old form from creeping back one row at a time.
func TestAuditActionsDocCitesSymbolsNotLineNumbers(t *testing.T) {
	raw := readRepoFile(t, "docs/AUDIT-ACTIONS.md")
	// Not anchored on a backtick: the shape is wrong in prose too, and this is
	// the same claim TestCommentsCiteSymbolsNotLineNumbers's lineCitation makes
	// about Go comments, widened to cover a cited .md as well as a cited .go.
	lineAnchored := regexp.MustCompile(`[A-Za-z0-9_./-]+\.(?:go|md):[0-9]`)
	for i, line := range strings.Split(raw, "\n") {
		if m := lineAnchored.FindString(line); m != "" {
			t.Errorf("docs/AUDIT-ACTIONS.md:%d pins a citation to a line number (%s…) — cite the symbol "+
				"instead (path/file.go#Symbol, path/file.go#Type.Method, or path/doc.md#heading-slug); a line "+
				"number is stale the moment anything above it moves, and every one of them is a hostage the "+
				"required build check does not need", i+1, m)
		}
	}
}

// dataFieldsCell returns docs/AUDIT-ACTIONS.md's Data-fields cell (the third
// `|`-delimited column) for a table row starting with `action`, tokenized into
// its backtick-quoted field names.
func dataFieldsCell(t *testing.T, root, action string) []string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(root, "docs", "AUDIT-ACTIONS.md"))
	if err != nil {
		t.Fatalf("read docs/AUDIT-ACTIONS.md: %v", err)
	}
	prefix := "| `" + action + "`"
	for _, line := range strings.Split(string(raw), "\n") {
		if !strings.HasPrefix(strings.TrimSpace(line), prefix) {
			continue
		}
		cells := strings.Split(line, "|")
		if len(cells) < 4 {
			t.Fatalf("docs/AUDIT-ACTIONS.md row for %q has fewer than the expected 5 columns", action)
		}
		var fields []string
		for _, m := range backtickSpan.FindAllStringSubmatch(cells[3], -1) {
			fields = append(fields, m[1])
		}
		return fields
	}
	t.Fatalf("docs/AUDIT-ACTIONS.md has no row for %q — re-anchor this guard", action)
	return nil
}

// TestAuditActionsDoc_UIOpenCloseDataFieldsMatchTheEmit pins the ui.open, ui.close and
// ui.start Data-fields cells to what the emit passes: `duration_sec` is
// computed only at close (s.auditUI's caller at internal/api/uigateway.go
// passes it in the ui.close call's map literal, not ui.open's), and
// TestAuditActionsDocCitationsAreLive only checks citation proximity, never
// the Data-fields column's content.
//
// Scoped to these two rows rather than a general derived parity check: the
// data argument arrives as a map literal at 223 emit call sites across four
// different wrapper shapes ([]byte, map[string]any, a typed EventData struct,
// one built by a helper), several behind indirection the existing forward
// guard's fixed-point wrapper resolution does not (and does not need to)
// follow for the ACTION argument. A general version would have to re-derive
// that whole shape for the data argument too; this pins the two rows with the
// same "read it back out of the source" method instead of hand
// re-typing a second copy of what the code passes.
func TestAuditActionsDoc_UIOpenCloseDataFieldsMatchTheEmit(t *testing.T) {
	root := repoRoot(t)
	src, err := os.ReadFile(filepath.Join(root, "internal", "api", "uigateway.go"))
	if err != nil {
		t.Fatalf("read internal/api/uigateway.go: %v", err)
	}
	mapLit := regexp.MustCompile("`([a-z0-9_]+)`|\"([a-z0-9_]+)\":")
	// auditUISession adds the portal and sponsor keys to every ui.* row after
	// the call site's literal, so they are part of what the emit passes.
	sessSrc, err := os.ReadFile(filepath.Join(root, "internal", "api", "uigateway_session.go"))
	if err != nil {
		t.Fatalf("read internal/api/uigateway_session.go: %v", err)
	}
	helperKeys := regexp.MustCompile(`data\["([a-z0-9_]+)"\]`).FindAllStringSubmatch(string(sessSrc), -1)
	if len(helperKeys) == 0 {
		t.Fatal("found no data[\"...\"] assignments in auditUISession — re-anchor this guard")
	}
	// It also copies a support helper's keys in from supportEntryFields (support_terminal.go).
	if strings.Contains(string(sessSrc), "supportEntryFields(") {
		termSrc, err := os.ReadFile(filepath.Join(root, "internal", "api", "support_terminal.go"))
		if err != nil {
			t.Fatalf("read internal/api/support_terminal.go: %v", err)
		}
		lit := regexp.MustCompile(`func supportEntryFields\([^)]*\) map\[string\]any \{\s*return map\[string\]any\{([^}]*)\}`).FindSubmatch(termSrc)
		if lit == nil {
			t.Fatal("could not find supportEntryFields' map literal in internal/api/support_terminal.go — re-anchor this guard")
		}
		for _, kv := range mapLit.FindAllStringSubmatch(string(lit[1]), -1) {
			helperKeys = append(helperKeys, []string{kv[0], kv[1] + kv[2]}) // one group is empty
		}
	}
	for _, tc := range []struct {
		action string
		call   *regexp.Regexp
	}{
		{"ui.open", regexp.MustCompile(`"ui\.open"[^\n]*\n\s*map\[string\]any\{([^}]*)\}`)},
		{"ui.close", regexp.MustCompile(`"ui\.close"[^\n]*\n\s*map\[string\]any\{([^}]*)\}`)},
		// ui.start emits from two call sites (success, failure); their literals are unioned.
		{"ui.start", regexp.MustCompile(`"ui\.start"[^\n]*\n\s*map\[string\]any\{([^}]*)\}`)},
	} {
		calls := tc.call.FindAllSubmatch(src, -1)
		if calls == nil {
			t.Fatalf("could not find the %s emit's map[string]any{...} literal in internal/api/uigateway.go — re-anchor this guard", tc.action)
		}
		emitted := map[string]bool{}
		for _, m := range calls {
			for _, kv := range mapLit.FindAllStringSubmatch(string(m[1]), -1) {
				for _, k := range kv[1:] {
					if k != "" {
						emitted[k] = true
					}
				}
			}
		}
		if len(emitted) == 0 {
			t.Fatalf("parsed 0 keys out of the %s emit's map literal — re-anchor this guard", tc.action)
		}
		for _, kv := range helperKeys {
			emitted[kv[1]] = true
		}
		documented := dataFieldsCell(t, root, tc.action)
		docSet := map[string]bool{}
		for _, f := range documented {
			docSet[f] = true
		}
		for k := range emitted {
			if !docSet[k] {
				t.Errorf("%s emits data field %q but docs/AUDIT-ACTIONS.md's row does not list it", tc.action, k)
			}
		}
		for _, f := range documented {
			if !emitted[f] {
				t.Errorf("docs/AUDIT-ACTIONS.md's %s row lists data field %q but the emit call does not pass it", tc.action, f)
			}
		}
	}
}

// TestAuditActionsDoc_PinnedRowsListTheirEmittedFields pins fields the Data-fields cells once left out: each
// field must still be a key its emit file passes (so the pin cannot outlive the code) and must be in the row.
// Not a derived parity check, for the reason TestAuditActionsDoc_UIOpenCloseDataFieldsMatchTheEmit gives.
func TestAuditActionsDoc_PinnedRowsListTheirEmittedFields(t *testing.T) {
	root := repoRoot(t)
	for _, pin := range []struct{ action, file, field string }{
		{"run.exec", "internal/api/runs_dispatch_start.go", "exit_code"},
		{"run.revive", "internal/api/run_revive.go", "pool_id"},
		{"run.revive", "internal/api/run_revive.go", "runner_id"},
		{"source.scan", "internal/api/source_scan.go", "suggested_egress"},
	} {
		src, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(pin.file)))
		if err != nil {
			t.Fatalf("read %s: %v", pin.file, err)
		}
		if !strings.Contains(string(src), `"`+pin.field+`":`) {
			t.Errorf("%s no longer passes %q for %s: re-anchor this pin", pin.file, pin.field, pin.action)
		}
		if !slices.Contains(dataFieldsCell(t, root, pin.action), pin.field) {
			t.Errorf("%s passes data field %q but docs/AUDIT-ACTIONS.md's %s row does not list it", pin.file, pin.field, pin.action)
		}
	}
}

// TestAuditActionsDoc_ConditionalEmitKeysAreDocumented extends the "read it back out of the source" method of
// TestAuditActionsDoc_UIOpenCloseDataFieldsMatchTheEmit to the conditional fields the pinned rows once left out:
// for each row, every key of the emit site's map literal must be in that action's Data-fields cell. The emit is
// found by its action string in its source file, and among that action's literals by a text only the row's own
// emit carries (marker); must is a key that literal has to pass, so a literal that dropped it fails here instead of
// passing with fewer keys. This checks keys against the doc one way only: a documented field the emit no longer
// passes is the other guards' business.
func TestAuditActionsDoc_ConditionalEmitKeysAreDocumented(t *testing.T) {
	root := repoRoot(t)
	keyLit := regexp.MustCompile(`"([a-z0-9_]+)":`)
	for _, row := range []struct{ name, action, file, marker, must string }{
		{"run.exec interactive_prepare", "run.exec", "internal/api/runs_dispatch_start.go", `"interactive_prepare"`, "exit_code"},
		{"run.revive pool refusal", "run.revive", "internal/api/run_revive.go", `"pool_id"`, "pool_id"},
		{"run.revive runner refusal", "run.revive", "internal/api/run_revive.go", `"runner_id"`, "runner_id"},
		{"source.scan success", "source.scan", "internal/api/source_scan.go", `"suggested_egress"`, "suggested_egress"},
	} {
		t.Run(row.name, func(t *testing.T) {
			src, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(row.file)))
			if err != nil {
				t.Fatalf("read %s: %v — re-anchor this guard", row.file, err)
			}
			// The action literal, then the call's arguments (no brace among them), then the map literal.
			call := regexp.MustCompile(`"` + regexp.QuoteMeta(row.action) + `",[^{]*mustJSON\(map\[string\]any\{([^}]*)\}`)
			emitted := map[string]bool{}
			for _, m := range call.FindAllSubmatch(src, -1) {
				if !strings.Contains(string(m[1]), row.marker) {
					continue
				}
				for _, kv := range keyLit.FindAllSubmatch(m[1], -1) {
					emitted[string(kv[1])] = true
				}
			}
			if len(emitted) == 0 || !emitted[row.must] {
				t.Fatalf("found no %s emit in %s whose map literal passes %s (keys %v) — re-anchor this guard", row.action, row.file, row.must, slices.Sorted(maps.Keys(emitted)))
			}
			docSet := dataFieldsCell(t, root, row.action)
			for _, k := range slices.Sorted(maps.Keys(emitted)) {
				if !slices.Contains(docSet, k) {
					t.Errorf("%s emits data field %q (%s) but docs/AUDIT-ACTIONS.md's row does not list it", row.action, k, row.file)
				}
			}
		})
	}
}

// TestAuditActionsForwardGuardCoversEveryEmitShape is the anchor under the
// forward guard: a guard that cannot see an emit helper, or one of the six
// packages docs/AUDIT-ACTIONS.md itself names, passes for the wrong reason.
//
// A guard's FIELD OF VIEW is part of its correctness, and a gap in it is
// invisible precisely because everything passes. So this asserts the view, not
// the verdict:
//
//   - the emitter set is derived and contains all three in-tree emit helpers,
//     at the right parameter index: `auditEvent`, (*Provider).audit and
//     auditFor. A hardcoded set that misses one lets a brand-new action added
//     through it leave the whole suite green.
//   - every action outside a narrower scan's reach is inside this one's. These
//     seven are documented, so the forward guard says nothing about them
//     either way — deleting their rows must fail.
func TestAuditActionsForwardGuardCoversEveryEmitShape(t *testing.T) {
	root := repoRoot(t)
	tr := parseAuditTree(t, root)

	// The action parameter's index in each helper's own signature.
	for name, want := range map[string]int{
		"auditEvent": 3, // (*Server).auditEvent(runID, actorType, actor, ACTION, ...)
		"audit":      3, // (*Provider).audit(ctx, runID, actor, ACTION, ...)
		"auditFor":   1, // auditFor(runID, ACTION, target, outcome, data)
	} {
		got, ok := tr.actionEmitters()[name]
		if !ok {
			t.Errorf("the derived emitter set does not contain %q — an audit helper the guard cannot see is an "+
				"undocumented action it cannot demand a row for", name)
			continue
		}
		if got != want {
			t.Errorf("emitter %q: action parameter index %d, want %d", name, got, want)
		}
	}

	seen := map[string]bool{}
	for _, e := range emittedAuditActions(t, root) {
		seen[e.action] = true
	}
	for _, action := range []string{
		// internal/identity/embedded, through the (*Provider).audit wrapper.
		"identity.mint", "identity.revoke",
		// internal/groundtruth, through auditFor and through const-valued
		// Action fields in composite literals.
		"kernel.process.exec", "kernel.network.connect", "kernel.file.write",
		"kernel.sensor.ping", "kernel.sensor.bypass",
		// The shapes that were already covered, so a refactor cannot trade one
		// blind spot for another.
		"drive.delete", "credential.mint", "approval.decide", "run.autostop",
	} {
		if !seen[action] {
			t.Errorf("audit action %q is emitted by non-test Go but the forward guard's scan does not see it — "+
				"deleting its docs/AUDIT-ACTIONS.md row would fail nothing", action)
		}
	}
}

// auditActionGrammarAllow is the same kind of honest exception auditActionAllow
// is for the forward guard: an action deliberately outside docs/AUDIT-ACTIONS.md's
// "Grammar" section, each with the reason it is not renamed.
var auditActionGrammarAllow = map[string]bool{
	// A service's health row (0.10 rc.8), named by the service-lifecycle plan before it met this grammar:
	// it records the health the sandbox reported, a noun with no imperative to stand in for it.
	"run.service.health": true,
	// An approval rule's dry-run row (0.10 SI-POLICY), named by the service-identity design and its upgrade note
	// ("Before you upgrade", quoted verbatim) before it met this grammar: it says what the rule would have done.
	"approval.policy.would_approve": true,
	// A workload's refused launch (0.10), named by the workloads design before it met this grammar.
	"workload.launch_refused": true,
	// CLI sign-in's refusal and reuse rows (0.10 ATT-LOGIN-SRV), named by the attach design
	// (DESIGN-ATTACH.md section 11.2) before they met this grammar; the CLI and console lanes build on them.
	"cli.session.refresh_refused": true,
	"cli.session.reuse_detected":  true,
	// The run-output retention sweep (0.8.6): recording.retention.sweep's sibling,
	// named with a fourth segment by its design before it met this grammar.
	"run.output.retention.sweep": true,
	// The in-kernel enforcement rows (0.11), named by the kernel enforcement design before they met this grammar: each
	// records what Tetragon already did, and killed_after says the call may have taken effect before the kill.
	"kernel.enforce.blocked":      true,
	"kernel.enforce.killed_after": true,
	// A run policy generation row (0.10.0), named by the audit design for the generation a revive starts,
	// a noun with no imperative to stand in for it; the row and its readers ship together.
	"run.policy.generation": true,
	// The proxy-start readback rows (0.10.0), named by the policy readback design before they met this grammar:
	// "enforced" and "unconfirmed" say what the start's check found, and "report_stale" names a report that
	// arrived too late to count. Each is a fact about a start that already happened, not an act to ask for.
	"run.policy.enforced":     true,
	"run.policy.unconfirmed":  true,
	"run.policy.report_stale": true,
	// An open session's unanswered re-check row (0.10), named by the session budget design before it met this
	// grammar: "unconfirmed" says what the window found, a state the session was in while no check answered, not
	// an act to ask for. It is the session sibling of run.policy.unconfirmed.
	"session.unconfirmed": true,
	// A sandbox's DNS lookup row (0.10), named by the DNS design before it met this grammar: "query" is a
	// noun, the lookup the run made, with no imperative to stand in for it.
	"run.dns.query": true,
	// An adopted run's pod row (0.12), named by the adopted-pod design before it met this grammar: it says what
	// Wardyn did with the pod a platform created (released it, or refused it), and "adoption" is the noun that
	// design gave the whole workload kind.
	"run.pod_adoption": true,
	// #1428's per-person Azure DevOps token rows, named by its plan and its
	// contract (ado_pat_contract.go) before they met this grammar; the docs lane
	// settles the audit names against it, not the lane that first emits them.
	"ado_pat.org_check":              true,
	"ado_pat.revoke.failed":          true,
	"ado_bearer.refused_mint_scopes": true,
	"ado_pat.mint.denied":            true,
	// Past tense. The single heaviest-cited action in the tree and a
	// compatibility surface docs/OPERATIONS.md already commits to by name; its
	// rename is its own reviewed change, not a rider on #205's.
	"authz.denied": true,
	// The approval-notification rows carry the names the notification design
	// and its issue fixed: each records something that already happened (a
	// notification went dead; a raise was held out of the outbox).
	"approval.notify.failed":     true,
	"approval.notify.suppressed": true,
	// The lease's two end-of-run rows (#568) landed on main after this grammar
	// did. "ended"/"expired" are past tense, and adding them to the closed verb
	// list would fail the list's OWN no-past-tense check below — so, like
	// authz.denied, they are allowlisted rather than renamed: an audit action
	// name is an append-only public code, not a rider on this PR's rename.
	"run.ended":         true,
	"run.ended.expired": true,
	// The sign-in lock's no-capacity row also landed on main after this
	// grammar did. "unserialized" ends in the same past-participle shape the
	// no-past-tense check rejects, for the same reason as the two above.
	"auth.signin_unserialized": true,
	// The lost-run rows (#574) are run.ended's siblings: the same kept-run
	// state, named the same way, so they are allowlisted with it rather than
	// renamed alone.
	"run.lost":         true,
	"run.lost.expired": true,
	// The 0.8 upgrade's two one-time rows (#548), written by migration
	// 0100_model_provider_conversion under the names the issue and its design
	// record fixed before this grammar saw them. Past tense on purpose: each
	// records a conversion that already happened, once, at upgrade.
	"workspace.llm_cred.migrated":  true,
	"model_provider.not_converted": true,
	// The key-custody and audit-retention designs fixed this name for the
	// per-subject key's destroy before the lane that first emits it met this
	// grammar. Past tense on purpose: it records the tombstone that was written.
	"principal_key.destroyed": true,
	// The 0.8.6 retention drop's chained event, fixed by its design record
	// (docs/design/0.8/0.8.6-ar.md). Past tense on purpose: it records a drop that has already
	// happened, written inside the drop's own transaction.
	"audit.retention.partition_dropped": true,
	// The audit-retention design fixed this name for the person-erasure act (the
	// POST /people/{principal}/erasure row) before the lane that first emits it
	// met this grammar. It ends in a noun, like authz.denied ends in a past tense.
	"person.erasure": true,
	// The issuer portal switch's two companion rows (0.10.2): "activate_override" is the override that rides with
	// portal_issuers.activate, and "old_client_seen" is a status, the older database client an alarm found, not an act
	// to ask for. Neither joins the shared verb list, which would let any action end in a past tense.
	"portal_issuers.activate_override": true,
	"portal_issuers.old_client_seen":   true,
	// The drive place fence's alarm row (0.11): "old_client_seen" is a status, the older database client its sample
	// found while drives are kept on runners, named after the issuer portal's alarm row it mirrors. It is not an act to
	// ask for, and does not join the shared verb list.
	"drive.place.old_client_seen": true,
	// The model provider service grant's secret rows (0.10.2): the suffix is the secret and the act on it, one compound
	// each, so it is an exception here and not a verb every action may end in.
	"model_provider.service_grant.secret_write":  true,
	"model_provider.service_grant.secret_delete": true,
}

// actionSegment is one dot-separated segment of an action name.
var actionSegment = regexp.MustCompile(`^[a-z][a-z0-9_]*$`)

// ruleSourceValue is `family:kebab`: kebab-case segments joined by colons, no
// dots. `<n>`/`<approval-id>` placeholders stand for a value filled at runtime.
var ruleSourceValue = regexp.MustCompile(`^[a-z]+(-[a-z]+)*(:[a-z0-9<>-]+)+$`)

// TestAuditActionsDoc_Grammar is #205's guard: every action row in
// docs/AUDIT-ACTIONS.md, and every suffix a wildcard family row names, is
// `<noun>[.<sub>].<verb>` — two or three segments, the last one a verb from the
// doc's own closed "**Verbs:**" list — and every row of the two `rule_source`
// tables is `family:kebab`. The verb list lives in the doc rather than here so
// the reader and the guard see one list; a new verb is an edit to it.
//
// Scoped to everything before "## Renamed in 0.8": that appendix's left column
// holds the old names on purpose.
func TestAuditActionsDoc_Grammar(t *testing.T) {
	root := repoRoot(t)
	raw, err := os.ReadFile(filepath.Join(root, "docs", "AUDIT-ACTIONS.md"))
	if err != nil {
		t.Fatalf("read docs/AUDIT-ACTIONS.md: %v", err)
	}
	body, _, ok := strings.Cut(string(raw), "## Renamed in 0.8")
	if !ok {
		t.Fatal(`docs/AUDIT-ACTIONS.md has no "## Renamed in 0.8" heading — this guard's scope boundary moved; re-anchor it`)
	}
	// One heading: this guard and the forward guard both cut at the first, so a
	// second copy would move their boundary without either noticing.
	if n := strings.Count(string(raw), "\n## Renamed in 0.8\n"); n != 1 {
		t.Fatalf(`docs/AUDIT-ACTIONS.md has %d "## Renamed in 0.8" headings, want 1 — fold them into one section`, n)
	}

	verbs := map[string]bool{}
	for _, line := range strings.Split(body, "\n") {
		if rest, ok := strings.CutPrefix(line, "**Verbs:**"); ok {
			for _, m := range backtickSpan.FindAllStringSubmatch(rest, -1) {
				verbs[m[1]] = true
			}
		}
	}
	if len(verbs) == 0 {
		t.Fatal(`docs/AUDIT-ACTIONS.md's "Grammar" section lists no **Verbs:** — re-anchor this guard`)
	}
	// "seed" is an imperative that happens to end in "ed"; the suffix test is
	// a past-tense heuristic, so the one real verb it misreads is named here.
	imperativeEndingInEd := map[string]bool{"seed": true}
	for v := range verbs {
		if !actionSegment.MatchString(v) || (strings.HasSuffix(v, "ed") && !imperativeEndingInEd[v]) {
			t.Errorf("docs/AUDIT-ACTIONS.md's verb list carries %q — a verb is one snake_case word in the imperative, never a past tense", v)
		}
	}

	checkAction := func(action string) {
		segs := strings.Split(action, ".")
		if len(segs) < 2 || len(segs) > 3 {
			t.Errorf("docs/AUDIT-ACTIONS.md: action %q has %d segments — the grammar is <noun>[.<sub>].<verb>, two or three", action, len(segs))
			return
		}
		for _, seg := range segs {
			if !actionSegment.MatchString(seg) {
				t.Errorf("docs/AUDIT-ACTIONS.md: action %q has a segment %q that is not snake_case", action, seg)
			}
		}
		if last := segs[len(segs)-1]; !verbs[last] {
			t.Errorf("docs/AUDIT-ACTIONS.md: action %q ends in %q, which is not in the Grammar section's verb list — "+
				"end it in a listed verb, add the verb to the list, or add the action to auditActionGrammarAllow with its reason", action, last)
		}
	}

	// Each table is an action table ("| Action |") or a rule_source table
	// ("| `rule_source` |"); a heading ends either.
	const actionTable, ruleSourceTable = 1, 2
	table, actions, sources := 0, 0, 0
	for _, line := range foldAuditReasonTables(t, strings.Split(body, "\n")) {
		trimmed := strings.TrimSpace(line)
		switch {
		case strings.HasPrefix(trimmed, "| Action |"):
			table = actionTable
			continue
		case strings.HasPrefix(trimmed, "| `rule_source` |"):
			table = ruleSourceTable
			continue
		case strings.HasPrefix(trimmed, "#"):
			table = 0
			continue
		}
		m := auditActionRow.FindStringSubmatch(trimmed)
		if m == nil {
			continue
		}
		switch table {
		case ruleSourceTable:
			sources++
			if !ruleSourceValue.MatchString(m[1]) {
				t.Errorf("docs/AUDIT-ACTIONS.md: rule_source %q is not family:kebab (kebab-case segments joined by colons, no dots)", m[1])
			}
		case actionTable:
			actions++
			if auditActionGrammarAllow[m[1]] {
				continue
			}
			family, wild := strings.CutSuffix(m[1], "*")
			if !wild {
				checkAction(m[1])
				continue
			}
			// A family row names its suffixes in its own text (`egress.allow`, …).
			member := regexp.MustCompile("`(" + regexp.QuoteMeta(family) + "[a-z_]+)`")
			members := member.FindAllStringSubmatch(trimmed, -1)
			if len(members) == 0 {
				t.Errorf("docs/AUDIT-ACTIONS.md: family row %q names none of its suffixes, so nothing holds them to the grammar", m[1])
			}
			for _, mm := range members {
				checkAction(mm[1])
			}
		}
	}
	if actions == 0 || sources == 0 {
		t.Fatalf("checked %d action rows and %d rule_source rows — a table's shape changed and this guard now checks nothing", actions, sources)
	}
	t.Logf("checked %d action rows, %d rule_source rows, %d verbs", actions, sources, len(verbs))
}
