// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package main

// The census that makes the isolation claim enforceable.
//
// Audit-chain link correctness rests on the isolation level of the transaction
// doing the writing: since 0056 the head read that decides prev_hash runs inside
// the inserting transaction, so a writer at REPEATABLE READ chains onto a head
// from before the previous writer committed and the verify sweep latches a
// permanent false tamper verdict. The level otherwise comes from
// default_transaction_isolation, a USERSET GUC any role can set per role or per
// database with no superuser involved.
//
// The tree answers that by PINNING the level on each audit-writing transaction,
// which overrides the GUC. The problem this file exists for is that the pin was
// asserted in prose long before it was true of every writer: db.go's boot ERROR
// told operators "Wardyn's own audit writers pin READ COMMITTED per transaction
// and are unaffected" while the broker's mint transaction was still on a bare
// Begin and still forked the chain — a false statement in an operator-facing log
// line, shipped by the same commit that wrote it, because nothing in the tree
// could contradict it.
//
// So: every transaction opened anywhere in the non-test tree is enumerated here
// and must be either PINNED or explicitly DECLARED with a reason. A new Begin
// reddens this test until somebody classifies it, and a declared site that
// disappears reddens it too, so the list cannot rot into a list of excuses for
// code that no longer exists. Classification is by AST, not by grepping for a
// symbol name: the sibling guard for the login re-stamp was defeated by a
// refactor that merely moved its symbol into a comment.

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"
)

// txSite is one Begin/BeginTx call: where it is, and what encloses it.
type txSite struct {
	rel  string // repo-relative file
	fn   string // enclosing function (Recv.Method for methods)
	call string // the call's source text
	body string // the enclosing function's source text
}

func (s txSite) key() string { return s.rel + ":" + s.fn }

// pinned reports whether this site fixes its own isolation level, by either of
// the two forms the tree uses: pgx.TxOptions{IsoLevel: pgx.ReadCommitted} on a
// BeginTx, or `SET TRANSACTION ISOLATION LEVEL READ COMMITTED` as the
// transaction's first statement (db.beginReadCommitted, whose executor interface
// deliberately carries no BeginTx).
func (s txSite) pinned() bool {
	if strings.Contains(s.call, "ReadCommitted") {
		return true
	}
	return strings.Contains(s.body, "SET TRANSACTION ISOLATION LEVEL READ COMMITTED")
}

// auditWriterPins are the transactions that WRITE audit_events. Each one must be
// pinned by the check above — this is the set db.go's operator-facing ERROR line
// makes a claim about, so it is named rather than derived: deriving "who writes
// audit_events" from the same source the claim is about would let both move
// together and prove nothing.
var auditWriterPins = map[string]string{
	"internal/store/store_runner_exit.go:PG.AcceptRunnerExit": "runner exit transition, durable receipt and chained audit commit atomically at READ COMMITTED",
	"internal/store/store_audit_insert.go:InsertAuditEvent":   "the control plane's audit writer: pool.BeginTx(pgx.ReadCommitted), then the chain lock, then the INSERT",
	"internal/broker/pgx.go:PgxStore.BeginReadCommitted":      "the broker's mint transaction: broker.mint opens it through the TxBeginner interface's ONLY opener, BeginReadCommitted (R3 HANDOFF-1), whose first statement is SET TRANSACTION ISOLATION LEVEL READ COMMITTED with a fail-closed rollback; insertAuditEventTx chains the mint's audit row inside it. The interface carries no bare Begin any more, so every caller of the seam is pinned by construction",
	"internal/db/db.go:beginReadCommitted":                    "the boot chain canary, which INSERTs a synthetic audit row and rolls it back",
}

// declaredNonAuditTx are the transactions that do NOT write audit_events, each
// with the reason it cannot. Adding an entry here is a deliberate, reviewable
// act; the alternative — an unlisted bare Begin — is what shipped the false
// claim in the first place.
var declaredNonAuditTx = map[string]string{
	"internal/recording/pgstore.go:underSavepoint": "a savepoint inside the caller's transaction (Begin on a pgx.Tx), " +
		"not a transaction of its own: the outer one is PGStore.runTx, pinned to READ COMMITTED. It runs only the stored " +
		"part's length read and byte compare, which read recordings and write nothing, audit_events included",
	"internal/store/egress_list_sources.go:PG.ReadEgressListsSnapshot": "reads the organisation's egress lists, their " +
		"sources and versions from one READ ONLY repeatable-read snapshot, so the merged list is one instant. Postgres " +
		"refuses any write in it, audit_events included",
	"internal/store/model_usage.go:PG.RunModelUsage": "reads a run's usage groups, reasons and url templates from one READ ONLY " +
		"repeatable-read snapshot, so the three describe one instant. Postgres refuses any write in it, audit_events included",
	"internal/store/model_usage_units.go:PG.UnitModelUsage": "reads the units' usage groups and reasons from one READ ONLY " +
		"repeatable-read snapshot, so the two describe one instant. Postgres refuses any write in it, audit_events included",
	"internal/store/auditchain.go:PG.VerifyAuditChain": "the verify sweep: one READ ONLY repeatable-read snapshot, so the " +
		"chain, the anchors, the high-water mark and the manifest are one instant. Postgres refuses any write in it, " +
		"audit_events included, so there is no head for it to chain onto stale",
	"internal/store/auditchain_range.go:PG.VerifyRecordingAuditRange": "the recording range check: one READ ONLY " +
		"repeatable-read snapshot, so the predecessor row, the range and the run's desktop rows are one instant. " +
		"Postgres refuses any write in it, audit_events included, so there is no head for it to chain onto stale",
	"internal/store/auditpartition.go:PG.partitionManifest": "finds one closed partition and reads its manifest from one READ ONLY " +
		"repeatable-read snapshot, so the partition's state and its manifest are one instant. Postgres refuses any write in it",
	"internal/store/auditretention.go:PG.AuditRetentionStatus": "reads the retention policy, the partitions and their eligibility " +
		"from one READ ONLY repeatable-read snapshot, so the three describe one instant. Postgres refuses any write in it",
	"internal/store/auditcheckpoint.go:PG.AuditCheckpointRange": "reads the high-water mark and the rows a new checkpoint " +
		"covers from one READ ONLY repeatable-read snapshot, so every row at or below the mark it read is visible. " +
		"Postgres refuses any write in it, audit_events included, so there is no head for it to chain onto stale",
	"internal/store/store_assistant_sessions.go:PG.ReadAssistantEvents": "reads one assistant session row and its events " +
		"from one READ ONLY repeatable-read snapshot, so the state, the letters and the page of events describe one " +
		"instant. Postgres refuses any write in it, audit_events included, so there is no head for it to chain onto stale",
	"internal/store/store_approval_policy.go:PG.decideApprovalTx": "opens its transaction with BeginTx pinned to READ " +
		"COMMITTED; the site this entry declares is the savepoint it opens inside that transaction with tx.Begin, which " +
		"is no new transaction and takes the enclosing one's isolation level. What runs in it is the decide UPDATE of " +
		"approvals, and the only trigger on that table (the approval policy fence) takes a row lock and raises an " +
		"error; no statement in it inserts into audit_events, so the savepoint writes no chain-linked row",
	"internal/db/db.go:applyMigration": "runs one migration's DDL and records it in schema_migrations; it never inserts " +
		"into audit_events, and migration DDL is not chain-linked",
	"internal/db/advisory_lock_keyed.go:AdvisoryLockKeyed": "exists ONLY to scope SET LOCAL lock_timeout around the " +
		"pg_advisory_lock that bounds the wait (SET LOCAL reverts at commit, so nothing leaks onto the pooled " +
		"connection). It carries no DML at all — no INSERT, UPDATE or DELETE, on audit_events or anything else — " +
		"so it writes no chain-linked row and its isolation level decides nothing. The LOCK it takes is " +
		"session-level and deliberately outlives the commit; the caller's guarded work runs afterwards, on its " +
		"own connection and its own transactions, which are classified on their own",
	"internal/maskmanifest/maskmanifest.go:Manifests.snapshot": "a READ ONLY REPEATABLE READ snapshot of one run's masking " +
		"manifest row and its value rows, read together so the revision it records is the one its values belong to. " +
		"It carries no INSERT, UPDATE or DELETE on any table, audit_events included, so it writes no chain-linked " +
		"row and its isolation level decides nothing. The transactions of this package that write (Manifests.insert, " +
		"Manifests.FenceSubject) pin READ COMMITTED and are classified by the census itself",
	"internal/db/db.go:replayTriggerMigrations": "re-executes the DDL of the trigger-defining migrations to restore " +
		"a dropped or impostor audit trigger, in ONE transaction so a failure partway cannot commit a superseded " +
		"function body. The replay set contains no DML at all — no INSERT, UPDATE or DELETE, on audit_events " +
		"or anything else — so this transaction writes no chain-linked row and its isolation level decides nothing. " +
		"That is not taken on trust: the set is DISCOVERED by content (db.triggerMigrationFiles), so " +
		"assertReplaySetIsPureDDL below re-derives it and checks, and a future migration that redefines the chain " +
		"trigger AND carries DML reddens this test instead of joining the replay silently",
	"cmd/wardynd/recovery_target.go:holdLiveLock": "the rehearsal's T3 probe: takes pg_advisory_xact_lock on a random key " +
		"and reads pg_locks, then rolls back. It carries no INSERT, UPDATE or DELETE on any table, audit_events " +
		"included, so it writes no chain-linked row and its isolation level decides nothing. The rehearsal's two " +
		"audit rows go through the recorder chain, whose transactions pin READ COMMITTED and are classified by the census",
	"cmd/wardynd/recovery_target.go:rehearseSession.readTx": "a READ ONLY transaction on the rehearsal's target backend " +
		"(the audit chain sweep, the pairing read and the key checks). Postgres refuses any write in it, " +
		"audit_events included, so there is no head for it to chain onto stale; the backend is also " +
		"default_transaction_read_only",
}

// auditChainTriggerName is the trigger whose migrations replayTriggerMigrations
// replays. Spelled here rather than imported: internal/db keeps it unexported,
// and a census that re-derived its subject from the package under scrutiny would
// move with it.
const auditChainTriggerName = "audit_events_chain"

// updateStatementRE matches an UPDATE statement's head (upper-cased input): UPDATE, an optional ONLY, a
// possibly schema-qualified table, an optional alias, then SET.
var updateStatementRE = regexp.MustCompile(`\bUPDATE\s+(ONLY\s+)?[\w."@]+(\s+(AS\s+)?\w+)?\s+SET\b`)

// assertReplaySetIsPureDDL re-derives replayTriggerMigrations' set the way
// db.triggerMigrationFiles does — by CONTENT, not by a list — and fails if any
// file in it carries DML. That is the whole claim declaredNonAuditTx makes about
// that transaction, checked against the set the code recomputes rather than
// asserted as a sentence about four filenames.
func assertReplaySetIsPureDDL(t *testing.T) {
	t.Helper()
	dir := filepath.Join(repoRoot(t), "internal", "db", "migrations")
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("read %s: %v", dir, err)
	}
	found := 0
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".sql") {
			continue
		}
		body, err := os.ReadFile(filepath.Join(dir, e.Name()))
		if err != nil {
			t.Fatalf("read migration %s: %v", e.Name(), err)
		}
		if !strings.Contains(string(body), "TRIGGER "+auditChainTriggerName) {
			continue
		}
		found++
		upper := strings.ToUpper(string(body))
		for _, dml := range []string{"INSERT INTO", "DELETE FROM"} {
			if strings.Contains(upper, dml) {
				t.Errorf("migration %s joins the boot-time replay set (it defines %s) and contains %q. "+
					"replayTriggerMigrations is DECLARED in declaredNonAuditTx as a transaction that cannot write "+
					"audit_events, and that declaration is now false: either pin the replay transaction to READ "+
					"COMMITTED or keep the replayed migrations pure DDL.", e.Name(), auditChainTriggerName, dml)
			}
		}
		// An UPDATE STATEMENT (UPDATE <table> SET ...), not the word: the append-only trigger the replay
		// re-creates is declared BEFORE UPDATE OR DELETE, an event list that is DDL.
		if loc := updateStatementRE.FindStringIndex(upper); loc != nil {
			t.Errorf("migration %s joins the boot-time replay set (it defines %s) and contains the UPDATE statement %q. "+
				"replayTriggerMigrations is DECLARED in declaredNonAuditTx as a transaction that cannot write "+
				"audit_events, and that declaration is now false: either pin the replay transaction to READ "+
				"COMMITTED or keep the replayed migrations pure DDL.", e.Name(), auditChainTriggerName, upper[loc[0]:loc[1]])
		}
	}
	if found == 0 {
		t.Fatalf("no migration in %s defines %s; this guard is scanning the wrong thing and the declaration it "+
			"backs is unchecked", dir, auditChainTriggerName)
	}
}

func TestEveryAuditWritingTransactionPinsReadCommitted(t *testing.T) {
	assertReplaySetIsPureDDL(t)
	sites := collectTxSites(t)
	if len(sites) == 0 {
		t.Fatal("the census found no Begin/BeginTx call in the tree at all; this guard is scanning the wrong thing")
	}

	seen := map[string]bool{}
	for _, s := range sites {
		seen[s.key()] = true
		switch {
		case s.pinned():
			// A pinned site needs no declaration, whatever it writes.
		case declaredNonAuditTx[s.key()] != "":
			// Declared, with a reason, as unable to reach audit_events.
		default:
			t.Errorf("%s opens a transaction that neither pins READ COMMITTED nor is declared unable to write "+
				"audit_events.\n\tIf it can reach audit_events, pin it: BeginTx(ctx, pgx.TxOptions{IsoLevel: "+
				"pgx.ReadCommitted}) — at REPEATABLE READ it chains onto a stale head and the verify sweep latches a "+
				"permanent false tamper verdict.\n\tIf it cannot, add it to declaredNonAuditTx with the reason. What "+
				"it must not be is unclassified: db.go's boot ERROR tells operators every Wardyn audit writer is "+
				"pinned, and nothing but this census makes that true.", s.key())
		}
	}

	// The named audit writers must be pinned BY THE CHECK, never merely present.
	for key, why := range auditWriterPins {
		if !seen[key] {
			t.Errorf("%s is gone or renamed (%s). It is one of the transactions db.go's boot ERROR line makes a "+
				"claim about — re-derive this census against its new shape rather than deleting the entry", key, why)
			continue
		}
		if declaredNonAuditTx[key] != "" {
			t.Errorf("%s is listed in BOTH auditWriterPins and declaredNonAuditTx; it writes audit_events, so it "+
				"cannot be excused from the pin", key)
		}
	}
	for _, s := range sites {
		why, isWriter := auditWriterPins[s.key()]
		if isWriter && !s.pinned() {
			t.Errorf("%s NO LONGER PINS READ COMMITTED, and it writes audit_events (%s). At REPEATABLE READ it "+
				"chains onto a head from before the previous writer committed: two rows claim one predecessor and "+
				"store.VerifyAuditChain reports 'a row was deleted or reordered' over a log nobody touched — "+
				"permanently, per the latch. db.go's boot ERROR currently tells operators this transaction is "+
				"pinned; unpinning it makes that line false.", s.key(), why)
		}
	}

	// A declaration for code that no longer exists is a reason nobody can check.
	for key := range declaredNonAuditTx {
		if !seen[key] {
			t.Errorf("declaredNonAuditTx still excuses %s, which no longer opens a transaction; drop the entry so "+
				"this list stays a description of the tree rather than a list of excuses", key)
		}
	}
}

// collectTxSites parses every non-test .go file under internal/, cmd/ and pkg/
// and returns each call to a .Begin(...) or .BeginTx(...) method.
func collectTxSites(t *testing.T) []txSite {
	t.Helper()
	root := repoRoot(t)
	var out []txSite
	for _, top := range []string{"internal", "cmd", "pkg"} {
		err := filepath.WalkDir(filepath.Join(root, top), func(path string, d os.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
				return nil
			}
			src, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			fset := token.NewFileSet()
			f, err := parser.ParseFile(fset, path, src, 0)
			if err != nil {
				return fmt.Errorf("parse %s: %w", path, err)
			}
			rel, err := filepath.Rel(root, path)
			if err != nil {
				return err
			}
			rel = filepath.ToSlash(rel)
			text := func(n ast.Node) string {
				return string(src[fset.Position(n.Pos()).Offset:fset.Position(n.End()).Offset])
			}
			for _, decl := range f.Decls {
				fn, ok := decl.(*ast.FuncDecl)
				if !ok || fn.Body == nil {
					continue
				}
				ast.Inspect(fn.Body, func(n ast.Node) bool {
					call, ok := n.(*ast.CallExpr)
					if !ok {
						return true
					}
					sel, ok := call.Fun.(*ast.SelectorExpr)
					if !ok || (sel.Sel.Name != "Begin" && sel.Sel.Name != "BeginTx") {
						return true
					}
					out = append(out, txSite{rel: rel, fn: funcName(fn), call: text(call), body: text(fn.Body)})
					return true
				})
			}
			return nil
		})
		if err != nil {
			t.Fatalf("walk %s: %v", top, err)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].key() < out[j].key() })
	return out
}

// funcName renders a declaration as Name or Receiver.Name, matching the keys
// above.
func funcName(fn *ast.FuncDecl) string {
	if fn.Recv == nil || len(fn.Recv.List) == 0 {
		return fn.Name.Name
	}
	typ := fn.Recv.List[0].Type
	if star, ok := typ.(*ast.StarExpr); ok {
		typ = star.X
	}
	if id, ok := typ.(*ast.Ident); ok {
		return id.Name + "." + fn.Name.Name
	}
	return fn.Name.Name
}
