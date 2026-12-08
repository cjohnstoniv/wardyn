// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package db

import (
	"fmt"
	"regexp"
	"sort"
	"strings"
	"testing"

	"github.com/cjohnstoniv/wardyn/internal/auth/oidc"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// allRunStates is the authoritative set of run states the control plane can
// persist. It is derived from the types constants so adding a new RunState
// without widening the DB CHECK constraint fails this test.
var allRunStates = []types.RunState{
	types.RunQueued,
	types.RunPending,
	types.RunStarting,
	types.RunRunning,
	types.RunWaiting,
	types.RunCompleted,
	types.RunStopped,
	types.RunArchived,
	types.RunFailed,
	types.RunKilled,
}

// stateInCheckRe captures the parenthesized value list of a `state IN ( ... )`
// CHECK clause in a migration (used for both the initial inline CHECK and any
// later ALTER ... ADD CONSTRAINT ... CHECK (state IN (...))).
var stateInCheckRe = regexp.MustCompile(`(?is)state\s+IN\s*\(([^)]*)\)`)

// quotedRe extracts single-quoted tokens like 'COMPLETED'.
var quotedRe = regexp.MustCompile(`'([^']+)'`)

// targetsAgentRunsRe matches a statement whose TARGET table is agent_runs
// (CREATE TABLE agent_runs / ALTER TABLE agent_runs). This must NOT match
// statements that merely FK-reference agent_runs (e.g. approval_requests's
// `REFERENCES agent_runs(id)`), which also carry their own state CHECK.
var targetsAgentRunsRe = regexp.MustCompile(
	`(?is)(?:CREATE\s+TABLE\s+(?:IF\s+NOT\s+EXISTS\s+)?|ALTER\s+TABLE\s+(?:ONLY\s+)?)agent_runs\b`)

// effectiveAgentRunStates returns the set of agent_runs.state values allowed
// after ALL migrations are applied in lexical order. The LAST migration that
// (re)defines a `state IN (...)` CHECK wins, mirroring how an ALTER replaces
// the prior constraint at runtime.
func effectiveAgentRunStates(t *testing.T) map[string]bool {
	t.Helper()
	entries, err := migrationFS.ReadDir("migrations")
	if err != nil {
		t.Fatalf("read migrations dir: %v", err)
	}
	names := make([]string, 0, len(entries))
	for _, e := range entries {
		if !e.IsDir() && strings.HasSuffix(e.Name(), ".sql") {
			names = append(names, e.Name())
		}
	}
	sort.Strings(names)

	var allowed map[string]bool
	for _, name := range names {
		data, err := migrationFS.ReadFile("migrations/" + name)
		if err != nil {
			t.Fatalf("read migration %s: %v", name, err)
		}
		// Process statement-by-statement (split on ';') so a `state IN (...)`
		// CHECK is attributed to its OWNING table. The approval_requests table
		// also has a state CHECK; only statements that mention agent_runs count.
		for _, stmt := range strings.Split(string(data), ";") {
			if !targetsAgentRunsRe.MatchString(stmt) {
				continue
			}
			loc := stateInCheckRe.FindStringSubmatch(stmt)
			if loc == nil {
				continue
			}
			vals := map[string]bool{}
			for _, q := range quotedRe.FindAllStringSubmatch(loc[1], -1) {
				vals[q[1]] = true
			}
			if len(vals) > 0 {
				allowed = vals // last writer (lexically-latest migration) wins
			}
		}
	}
	return allowed
}

// TestAgentRunStateCheckCoversAllStates is the always-on guard for the
// COMPLETED state: the completion watcher transitions runs to COMPLETED, so a
// CHECK that omits it rejects the UPDATE in Postgres and runs never reach
// terminal (credentials never revoked). This test fails if any types.RunState
// is not permitted by the effective CHECK.
func TestAgentRunStateCheckCoversAllStates(t *testing.T) {
	allowed := effectiveAgentRunStates(t)
	if allowed == nil {
		t.Fatal("no agent_runs state CHECK found in migrations")
	}
	for _, s := range allRunStates {
		if !allowed[string(s)] {
			t.Errorf("run state %q is not allowed by the agent_runs.state CHECK constraint; "+
				"add it to a migration (a run in this state cannot be persisted)", s)
		}
	}
	// Guard the other direction too: the CHECK must not allow states the code
	// does not define (catches typos in migrations).
	known := map[string]bool{}
	for _, s := range allRunStates {
		known[string(s)] = true
	}
	for s := range allowed {
		if !known[s] {
			t.Errorf("agent_runs.state CHECK allows %q which is not a defined types.RunState", s)
		}
	}
}

// checkInRe returns a regexp matching a `<column> IN ( ... )` CHECK clause —
// the general form of stateInCheckRe, parameterized by column so the parity
// guard below can reuse the same parsing for every closed enum, not just
// agent_runs.state.
func checkInRe(column string) *regexp.Regexp {
	return regexp.MustCompile(`(?is)` + regexp.QuoteMeta(column) + `\s+IN\s*\(([^)]*)\)`)
}

// targetsTableRe returns a regexp matching a statement whose TARGET table is
// `table` (CREATE TABLE table / ALTER TABLE table) — the general form of
// targetsAgentRunsRe, parameterized by table name. Must NOT match a statement
// that merely FK-references table.
func targetsTableRe(table string) *regexp.Regexp {
	return regexp.MustCompile(
		`(?is)(?:CREATE\s+TABLE\s+(?:IF\s+NOT\s+EXISTS\s+)?|ALTER\s+TABLE\s+(?:ONLY\s+)?)` + regexp.QuoteMeta(table) + `\b`)
}

// quotedAnyRe extracts single-quoted tokens INCLUDING the empty one. quotedRe
// (`'([^']+)'`) requires at least one character between the quotes, which is why
// 0039 hoisted `decision_scope = ”` out of its IN-list: on
// IN (”,'once',...) that regexp matches the COMMAS between the quotes rather
// than the values. The whole-expression parser below has to see ” wherever it
// is written, so it uses this one.
var quotedAnyRe = regexp.MustCompile(`'([^']*)'`)

// sqlLineCommentRe matches a `--` comment to end of line. The migrations in this
// tree are comment-heavy and several of those comments contain the word CHECK
// followed by a parenthesis, so checkExprs strips them before scanning; a regex
// that reads a comment as SQL would attribute a constraint to prose.
var sqlLineCommentRe = regexp.MustCompile(`(?m)--[^\n]*`)

// balancedParen returns the text between the parenthesis at s[open] and its
// match, plus the index of that closing parenthesis. Single-quoted literals are
// skipped, so a parenthesis inside a value cannot unbalance the scan.
func balancedParen(s string, open int) (inner string, closeAt int, ok bool) {
	if open >= len(s) || s[open] != '(' {
		return "", 0, false
	}
	depth, inQuote := 0, false
	for i := open; i < len(s); i++ {
		switch {
		case inQuote:
			if s[i] == '\'' {
				inQuote = false
			}
		case s[i] == '\'':
			inQuote = true
		case s[i] == '(':
			depth++
		case s[i] == ')':
			depth--
			if depth == 0 {
				return s[open+1 : i], i, true
			}
		}
	}
	return "", 0, false
}

// checkExprs returns the FULL expression of every CHECK constraint in stmt — the
// balanced-parenthesis text after each CHECK keyword.
//
// Reading the whole expression is the point. The parser this replaces went
// straight for the first `<column> IN (...)` list and read nothing else, so any
// value admitted by a disjunct OUTSIDE that list was invisible to the parity
// guard: `CHECK (decision_scope IN ('once','run','until','always') OR
// decision_scope = 'ZZZSNEAK')` was accepted by the database and reported clean
// by a test whose own doc promises the opposite direction.
func checkExprs(stmt string) []string {
	stmt = sqlLineCommentRe.ReplaceAllString(stmt, " ")
	lower := strings.ToLower(stmt)
	var out []string
	for i := 0; i < len(stmt); {
		j := strings.Index(lower[i:], "check")
		if j < 0 {
			return out
		}
		k := i + j + len("check")
		for k < len(stmt) && (stmt[k] == ' ' || stmt[k] == '\t' || stmt[k] == '\n' || stmt[k] == '\r') {
			k++
		}
		inner, closeAt, ok := balancedParen(stmt, k)
		if !ok {
			i = i + j + len("check")
			continue
		}
		out = append(out, inner)
		i = closeAt + 1
	}
	return out
}

// checkGlueRe is everything a CHECK expression may be left holding once every
// value-bearing clause for the column has been removed: parentheses, whitespace
// and OR. Anything else means the parser did not model the constraint, and the
// caller FAILS rather than returning a set it cannot stand behind — an AND, a
// second column, a function call, a range test all narrow or widen what the
// database accepts in ways an IN-list cannot express.
var checkGlueRe = regexp.MustCompile(`(?is)^[\s()]*(?:OR[\s()]*)*$`)

// columnCheckValues returns every value expr admits for column, or an error
// naming what it could not model. It understands two forms — `col IN (...)` and
// `col = 'literal'` — which is what this tree's migrations actually write, and
// it refuses to guess at anything else.
func columnCheckValues(expr, column string) (map[string]bool, error) {
	vals := map[string]bool{}
	rest := expr
	if loc := checkInRe(column).FindStringSubmatchIndex(rest); loc != nil {
		for _, q := range quotedAnyRe.FindAllStringSubmatch(rest[loc[2]:loc[3]], -1) {
			vals[q[1]] = true
		}
		rest = rest[:loc[0]] + " " + rest[loc[1]:]
	}
	eqRe := regexp.MustCompile(`(?is)` + regexp.QuoteMeta(column) + `\s*=\s*'([^']*)'`)
	for {
		loc := eqRe.FindStringSubmatchIndex(rest)
		if loc == nil {
			break
		}
		vals[rest[loc[2]:loc[3]]] = true
		rest = rest[:loc[0]] + " " + rest[loc[1]:]
	}
	if !checkGlueRe.MatchString(rest) {
		return nil, fmt.Errorf("the CHECK expression %q holds a clause this parser cannot model (%q). "+
			"Model it here or state it in the migration - a parity guard that silently reads only part of a "+
			"constraint reports the DB and the Go set as agreeing when they do not", expr, strings.TrimSpace(rest))
	}
	return vals, nil
}

// effectiveCheckValues returns the set of values a `table.column` CHECK allows
// after ALL migrations are applied in lexical order — the LAST migration that
// (re)defines it wins, same rule as effectiveAgentRunStates, generalized past
// agent_runs.state to the closed enums below. Reuses readMigrationNames
// (db_test.go).
//
// It parses the whole expression, not the first IN-list. Reading only the list
// made this guard blind in the direction its own test states explicitly ("the
// CHECK must not allow values the code does not define"): a disjunct outside the
// list was never seen, and approvals.decision_scope already carries one. A
// counterfactual `OR decision_scope = 'ZZZSNEAK'` added to 0039 was admitted by
// the live database and left this test green.
// renamedTables maps a table to the name the migrations that created it used: 0201 renamed the
// governance tables, and the CHECK still reads under the old name in 0052.
var renamedTables = map[string]string{
	"governance_memberships": "governance_assignments",
	"governance_units":       "governance_profiles",
}

func effectiveCheckValues(t *testing.T, table, column string) map[string]bool {
	t.Helper()
	targetsRe := targetsTableRe(table)
	oldRe := targetsRe
	if old, ok := renamedTables[table]; ok {
		oldRe = targetsTableRe(old)
	}
	inRe := checkInRe(column)
	var allowed map[string]bool
	for _, name := range readMigrationNames(t) {
		data, err := migrationFS.ReadFile("migrations/" + name)
		if err != nil {
			t.Fatalf("read migration %s: %v", name, err)
		}
		// Process statement-by-statement so the CHECK is attributed to its
		// OWNING table, not merely a table that mentions the column name.
		for _, stmt := range strings.Split(string(data), ";") {
			if !targetsRe.MatchString(stmt) && !oldRe.MatchString(stmt) {
				continue
			}
			for _, expr := range checkExprs(stmt) {
				if !inRe.MatchString(expr) {
					continue
				}
				vals, err := columnCheckValues(expr, column)
				if err != nil {
					t.Fatalf("%s: %s.%s: %v", name, table, column, err)
				}
				if len(vals) > 0 {
					allowed = vals // last writer (lexically-latest migration) wins
				}
			}
		}
	}
	return allowed
}

// stringSet builds a lookup set from literal values — closedEnumCheck.known
// for the enums below.
func stringSet(vals ...string) map[string]bool {
	out := make(map[string]bool, len(vals))
	for _, v := range vals {
		out[v] = true
	}
	return out
}

// workspaceStatusValues is shared by workspaces.status and sources.status:
// 0031 gave sources the identical status vocabulary types.WorkspaceStatus
// already defines for workspaces (pending_scan/scanning/scanned/error).
func workspaceStatusValues() map[string]bool {
	return stringSet(
		string(types.WorkspacePendingScan), string(types.WorkspaceScanning),
		string(types.WorkspaceScanned), string(types.WorkspaceError),
	)
}

// enumSet is 0054's three closed sets, derived from the exported slices in
// internal/types rather than re-listed here: a fifth backend (or template, or
// reclaim intent) added to the Go side without widening the migration's CHECK
// fails this test, which is the whole point of the pin.
func enumSet[T ~string](vals []T) map[string]bool {
	out := make(map[string]bool, len(vals))
	for _, v := range vals {
		out[string(v)] = true
	}
	return out
}

// closedEnumCheck is one Go-const-vs-DB-CHECK parity case beyond
// agent_runs.state: a table.column whose CHECK the DB enforces against a
// small closed set the Go side also defines. Adding a value on one side
// without the other reproduces the COMPLETED-state incident
// TestAgentRunStateCheckCoversAllStates exists to catch.
type closedEnumCheck struct {
	table, column string
	known         map[string]bool
}

// TestClosedEnumChecksMatchConstants extends the always-on parity guard past
// agent_runs.state to the closed enums 0029/0031 shipped: workspaces.status,
// sources.status, sources.kind and base_images.kind had no equivalent guard,
// so any of them could silently drift the way agent_runs.state once did.
func TestClosedEnumChecksMatchConstants(t *testing.T) {
	for _, c := range closedEnumChecks() {
		t.Run(c.table+"."+c.column, func(t *testing.T) {
			allowed := effectiveCheckValues(t, c.table, c.column)
			if allowed == nil {
				t.Fatalf("no %s.%s CHECK found in migrations", c.table, c.column)
			}
			compareClosedEnum(t, c, allowed, "the migrations' CHECK")
		})
	}
}

// compareClosedEnum asserts a set of admitted values against the Go constants,
// in BOTH directions, and is shared by the migration-text guard above and the
// live-catalog guard in migrations_check_pg_test.go — so the two can never come
// to different ideas of what parity means.
func compareClosedEnum(t *testing.T, c closedEnumCheck, allowed map[string]bool, source string) {
	t.Helper()
	compareClosedEnumTo(t, c, allowed, source)
}

// enumReporter is the slice of *testing.T compareClosedEnumTo needs, so the
// live-catalog guard's counterfactual can assert that this comparison FAILS on a
// widened constraint without failing the test that proves it.
type enumReporter interface {
	Helper()
	Errorf(format string, args ...any)
}

func compareClosedEnumTo(t enumReporter, c closedEnumCheck, allowed map[string]bool, source string) {
	t.Helper()
	for v := range c.known {
		if !allowed[v] {
			t.Errorf("%s: %s.%s does not allow %q, which the Go side defines", source, c.table, c.column, v)
		}
	}
	for v := range allowed {
		if !c.known[v] {
			t.Errorf("%s: %s.%s allows %q, which is not a defined Go constant", source, c.table, c.column, v)
		}
	}
}

// closedEnumChecks is the table of columns whose CHECK must agree with a closed
// Go set. It is a FUNCTION rather than a literal inside one test because two
// guards read it: the always-on one over the migration text, and the PG-backed
// one over what the database actually enforces. A case that existed in only one
// of them would be a case whose two answers nobody compared.
func closedEnumChecks() []closedEnumCheck {
	return []closedEnumCheck{
		{"workspaces", "status", workspaceStatusValues()},
		{"sources", "status", workspaceStatusValues()},
		{"sources", "kind", stringSet(string(types.SourceLocalDir), string(types.SourceRepo))},
		// The EMPTY STRING is in this set on purpose, and it is what the
		// whole-expression parser made visible. 0039 wrote the column as
		// NOT NULL DEFAULT '' and hoisted '' into its own OR disjunct rather
		// than listing it inside IN (...) — deliberately, to work around
		// quotedRe requiring at least one character between the quotes. The
		// side effect was that the guard read only the IN-list and never saw
		// the disjunct at all, so any value hung off an OR was admitted by the
		// database and reported clean here. '' is a real, defined state of this
		// column ("no decision recorded", honest for a PENDING row), so it
		// belongs in the Go-side set rather than being filtered back out of the
		// parse — filtering it would put the blindness straight back.
		// 0062: the approvals FSM's own state column. It carried a CHECK from
		// 0001 that no parity guard read, so CANCELLED (added for the
		// terminal-run cascade, approval.CancelForRun) could have been defined
		// in Go and rejected by Postgres with every gate green -- the exact
		// shape of the COMPLETED incident TestAgentRunStateCheckCoversAllStates
		// exists for.
		// DERIVED, not re-listed: a hand-typed set here compares the migration
		// against the test's own memory of the enum, so a sixth ApprovalState
		// defined in Go and rejected by Postgres would leave every gate green —
		// the exact blindness this entry was added to close. types.ApprovalStates
		// is the closed list beside the constants, and internal/types'
		// TestApprovalStatesCoversEveryConstant reds if a constant is added
		// without it.
		{"approvals", "state", enumSet(types.ApprovalStates)},
		// 0064: approvals.KIND, which carried an inline CHECK from 0001 that no
		// parity guard read at all — the same blindness 0062 closed one column
		// over, left open on the column beside it. credential_reauth (the
		// mid-run re-auth request) is the kind that would have been written by
		// Go and rejected by Postgres with every gate green. DERIVED from
		// types.ApprovalKinds for the reason the state entry above gives.
		{"approvals", "kind", enumSet(types.ApprovalKinds)},
		// 0292: the run row's data_out rule, NULL for a run with none on its row.
		{"agent_runs", "data_out", stringSet(string(types.TransferAllowed), string(types.TransferReview), string(types.TransferBlocked))},
		// 0118: the notification outbox's own lifecycle, derived for the same reason.
		{"approval_notifications", "state", enumSet(types.ApprovalNotifyStates)},
		{"approvals", "decision_scope", stringSet(
			string(types.ScopeOnce), string(types.ScopeRun), string(types.ScopeUntil), string(types.ScopeAlways),
			"", // 0039's NOT NULL DEFAULT '' — see above
		)},
		// 0042's two closed enums. capability_grants.capability is deliberately
		// NOT here: it carries no CHECK at all (the kind set is one Go slice in
		// internal/api, validated at the write boundary) — see the migration.
		{"capability_grants", "subject_type", stringSet(
			string(types.CapabilitySubjectUser), string(types.CapabilitySubjectGroup),
			string(types.CapabilitySubjectAll), string(types.CapabilitySubjectUserType),
		)},
		{"capability_grants", "effect", stringSet(
			string(types.CapabilityAllow), string(types.CapabilityDeny),
		)},
		// base_images.kind has no typed Go enum (types.BaseImageEntry.Kind is a
		// plain string — internal/types/workspace_contract.go) and is validated
		// ad hoc in internal/api/base_images.go, so this literal list IS the
		// closed set, not a derived one.
		{"base_images", "kind", stringSet("registry", "custom", "byo", types.BaseImageKindPrewrapped)},
		// 0237: a prewrapped row's registration check. NULL on every other kind (the CHECK admits NULL).
		{"base_images", "check_status", stringSet(
			types.BaseImageCheckChecking, types.BaseImageCheckReady, types.BaseImageCheckRefused,
		)},
		// 0051's role — a small, complete set with real Go constants (unlike
		// capability_grants.capability above), so it gets a CHECK and this pin.
		// Pinned to the CONSTANTS oidc.ValidRole itself accepts, never a
		// literal list: 0.7 added the third tier (RoleSecurityAdmin) and
		// widened ValidRole for it, which left POST /access/mappings
		// accepting a role 0051's CHECK still refused — a write that passed
		// API validation and then 500'd at the database. 0053 widens the
		// CHECK; naming the constants here is what makes a FOURTH role
		// impossible to land on one side only — which it now is, in BOTH
		// directions, because the set is DERIVED from oidc.Roles rather than
		// typed out here a third time. Hand-enumerating it made this case blind
		// in the Go-widens-first direction: oidc.ValidRole could accept a fourth
		// role the CHECK refused and this test stayed green, which is exactly
		// the incident 0053 documents (security_admin passed the /access write
		// boundary and then 500'd at the database). Only the opposite direction
		// was caught, by the "allows X which is not a defined Go constant"
		// branch. The user_drives cases below already derived; this one did not.
		{"role_mappings", "role", stringSet(oidc.Roles...)},
		// 0060's api_tokens.role, derived from the SAME slice for the same
		// reason. 0045 shipped this column with no CHECK and said why: "the two
		// values are Go constants ... any other value is inert (fail closed),
		// never a privilege." 0.7 made the column carry the caller's verbatim
		// session role instead of a two-valued re-derivation, so security_admin
		// is written here and is NOT inert -- isSecurityOperator gates the whole
		// securityOps route group on it. The argument's content was "the
		// privileged set is a singleton", which is now a pair and grows with
		// every tier, so it cannot be restated in a form that survives a fourth
		// role. 0060 adds the CHECK; this case is what keeps it and oidc.Roles
		// moving together, and is what makes ADDING the CHECK safe -- without it
		// the constraint would re-import 0053's incident onto token minting.
		{"api_tokens", "role", stringSet(oidc.Roles...)},
		// 0199: CLI sign-in's closed sets, each the Go list beside its constants (internal/types
		// cli_sign_in.go), so a kind, mode, store, decision or end reason added on one side only fails here.
		{"api_tokens", "kind", stringSet(types.APITokenKinds...)},
		{"cli_sessions", "store", stringSet(types.CLIStores...)},
		{"inbound_trusts", "scope", stringSet(types.InboundTrustScopes...)},
		{"cli_sessions", "end_reason", stringSet(types.CLISessionEndReasons...)},
		{"cli_sign_ins", "mode", stringSet(types.CLISignInModes...)},
		{"cli_sign_ins", "store", stringSet(types.CLIStores...)},
		{"cli_sign_ins", "decision", stringSet(types.CLISignInDecisions...)},
		// 0052's governance_assignments.subject_type — the SAME closed enum
		// capability_grants.subject_type above carries, reused rather than
		// re-enumerated (types.CapabilitySubjectType is the one Go definition
		// for "who is this row written against"). Pinned here so a fourth
		// subject type cannot land on one table's CHECK and not the other's,
		// which is precisely the drift this test exists to catch — and note
		// there is NO governance_profiles.limits pin: that column carries no
		// CHECK at all, on the same "closed Go enum validated at the write
		// boundary" doctrine 0042's capability column follows.
		{"governance_memberships", "subject_type", stringSet(
			string(types.CapabilitySubjectUser), string(types.CapabilitySubjectGroup),
			string(types.CapabilitySubjectAll), string(types.CapabilitySubjectUserType),
		)},
		// 0054's three user_drives enums, each pinned to the Go set the write
		// boundary validates against (types.DriveBackend.Valid,
		// HomeTemplate.Valid, DriveReclaim.Valid) rather than to a literal
		// list. Every one of the three decides something a drifted CHECK would
		// turn into a 500 on an admin surface the console offers — the exact
		// half-open window 0053 closed for role_mappings.role.
		//
		// backend is the sharpest of them: it decides which RUNNER can mount a
		// drive and whether Wardyn ALLOCATES the object or refuses because one
		// is missing, so a fifth backend landing in Go without the CHECK is a
		// write that passes validation and is refused by Postgres immediately
		// after.
		{"user_drives", "backend", enumSet(types.DriveBackends)},
		{"user_drives", "home_template", enumSet(types.HomeTemplates)},
		{"user_drives", "reclaim", enumSet(types.DriveReclaims)},
		// 0067's fourth: which half of a minted object name carries the drive
		// (the variable-width slug, or the drive's own fixed-width id — see
		// types.DriveObjectScheme). Pinned for the same reason the other three
		// are: a value landing in Go without the CHECK is a write that passes
		// validation and 500s at the database.
		{"user_drives", "object_scheme", enumSet(types.DriveObjectSchemes)},
		// user_drive_grants.subject_type is the SAME closed enum the two tables
		// above carry, reused rather than re-enumerated — one Go definition for
		// "who is this row written against". Pinned here so a fourth subject
		// type cannot land on two tables' CHECKs and not the third's.
		//
		// THIS ONE TABLE DIFFERS: it also accepts types.DriveSubjectPortal (0297),
		// which names an issuer portal and is a drive allocation's subject only.
		// capability_grants and governance_assignments never learn it, so they stay
		// on the four capability subject types.
		{"user_drive_grants", "subject_type", stringSet(
			string(types.CapabilitySubjectUser), string(types.CapabilitySubjectGroup),
			string(types.CapabilitySubjectAll), string(types.CapabilitySubjectUserType),
			string(types.DriveSubjectPortal),
		)},
		// Why the org stopped waiting for a runner's resident erase. The Go set
		// is store.ResidentAbandon*, which this package cannot import (store
		// imports db); TestResidentAbandonReasonsMatchStore, in the external
		// db_test package, holds this entry to those constants.
		{"runner_resident_runs", "abandoned_reason", stringSet("runner_revoked", "runner_deleted", "expired_unconfirmed")},
	}
}

// cappedRoleCheckRe is the WHOLE shape of ssh_public_keys' capped CHECK
// (`NOT capped OR role = '<literal>'`, 0070 then 0074), anchored, capturing
// the role literal. The clause is `NOT <bool column> OR <column> =
// '<literal>'`, a shape closedEnumChecks cannot express (it models `col IN
// (...)` and bare `col = 'literal'`, not a second column ORed in — see
// columnCheckValues and checkGlueRe), so this constraint is pinned with its
// own narrow parser rather than folded into that case table.
var cappedRoleCheckRe = regexp.MustCompile(`(?is)^\s*NOT\s+capped\s+OR\s+role\s*=\s*'([^']*)'\s*$`)

var (
	mentionsCappedRe = regexp.MustCompile(`(?i)\bcapped\b`)
	addConstraintRe  = regexp.MustCompile(`(?is)ADD\s+CONSTRAINT\s+(\w+)`)
	dropConstraintRe = regexp.MustCompile(`(?is)DROP\s+CONSTRAINT\s+(?:IF\s+EXISTS\s+)?(\w+)`)
)

// effectiveCappedSSHRole returns the role literal ssh_public_keys' capped
// CHECK admits, after ALL migrations are applied in lexical order — the LAST
// migration that (re)defines the constraint wins, the same rule
// effectiveCheckValues and effectiveAgentRunStates use. It fails closed the
// way columnCheckValues does: any ssh_public_keys CHECK that mentions capped
// but is not exactly that shape stops the test, and dropping the cap without
// re-adding it leaves no literal to return.
func effectiveCappedSSHRole(t *testing.T) (string, bool) {
	t.Helper()
	targetsRe := targetsTableRe("ssh_public_keys")
	var literal, constraint string
	found := false
	for _, name := range readMigrationNames(t) {
		data := readMigration(t, name)
		for _, stmt := range strings.Split(data, ";") {
			if !targetsRe.MatchString(stmt) {
				continue
			}
			for _, m := range dropConstraintRe.FindAllStringSubmatch(sqlLineCommentRe.ReplaceAllString(stmt, " "), -1) {
				if found && m[1] == constraint {
					found = false
				}
			}
			for _, expr := range checkExprs(stmt) {
				if !mentionsCappedRe.MatchString(expr) {
					continue
				}
				m := cappedRoleCheckRe.FindStringSubmatch(expr)
				if m == nil {
					t.Fatalf("%s: ssh_public_keys CHECK %q mentions capped but is not `NOT capped OR role = '<literal>'`. "+
						"Model the new shape here - a guard that skips a cap it cannot read reports a broken cap as pinned",
						name, strings.TrimSpace(expr))
				}
				literal, found = m[1], true // last writer (lexically-latest migration) wins
				constraint = ""
				if a := addConstraintRe.FindStringSubmatch(stmt); a != nil {
					constraint = a[1]
				}
			}
		}
	}
	return literal, found
}

// TestSSHCappedRoleCheckPinnedToRoleUser guards the ONE role-literal CHECK
// closedEnumChecks cannot model: ssh_public_keys' `NOT capped OR role =
// '<literal>'` (0070, renamed by 0074's tier rename). Unlike
// role_mappings.role and api_tokens.role, that literal was hand-typed rather
// than derived from oidc.Roles in the migration SQL itself (SQL cannot
// reference a Go constant), so nothing previously caught a drift between the
// two — the same blindness 0053 closed for role_mappings.role, one CHECK
// shape over. A capped key is, by construction, pinned to the ONE non-admin
// tier (0070's whole point: a key registered in the user view can never read
// admin), so the literal must equal oidc.RoleUser and nothing else.
func TestSSHCappedRoleCheckPinnedToRoleUser(t *testing.T) {
	literal, found := effectiveCappedSSHRole(t)
	if !found {
		t.Fatal("no ssh_public_keys capped-role CHECK found in migrations")
	}
	if literal != oidc.RoleUser {
		t.Errorf("ssh_public_keys' capped CHECK pins role = %q, want %q (oidc.RoleUser) — a capped key must never "+
			"be able to hold a role the Go side does not call the non-admin tier", literal, oidc.RoleUser)
	}
	for _, other := range []string{oidc.RoleAdmin, oidc.RoleSecurityAdmin} {
		if literal == other {
			t.Errorf("ssh_public_keys' capped CHECK pins role = %q, which is a PRIVILEGED role (%s) — a capped key "+
				"would then be able to read it, defeating the whole cap", literal, other)
		}
	}
}
