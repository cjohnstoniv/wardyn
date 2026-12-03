// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package broker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/audit"
	"github.com/cjohnstoniv/wardyn/internal/egress/proxy"
	"github.com/cjohnstoniv/wardyn/internal/identity"
	"github.com/cjohnstoniv/wardyn/internal/notify"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// TestBranchNamespaceLockstepWithProxy fails on DRIFT between the namespace the
// broker STAMPS into github_token metadata (branchNamespaceFormat) and the
// prefix the git-broker proxy ENFORCES (proxy.BranchNSPrefix): changing one
// without the other would leave enforcement silently diverged from the
// documented metadata. Neither package imports the other outside this test.
func TestBranchNamespaceLockstepWithProxy(t *testing.T) {
	id := uuid.New()
	want := "refs/heads/" + strings.TrimSuffix(fmt.Sprintf(branchNamespaceFormat, id.String()), "*")
	if got := proxy.BranchNSPrefix(id); got != want {
		t.Fatalf("proxy enforces %q, broker stamps %q — lockstep broken", got, want)
	}
}

// ---- fakes (no Postgres) -------------------------------------------------

type fakeGrant struct {
	runID uuid.UUID
	spec  types.GrantSpec
}

type fakeApproval struct {
	id        uuid.UUID
	runID     uuid.UUID
	grantID   uuid.UUID
	kind      string
	scope     json.RawMessage
	state     types.ApprovalState
	mintedJTI string
	reason    string
	// decScope mirrors approvals.decision_scope AS STORED. "" is the shipped
	// value for every credential approval (the column's NOT NULL DEFAULT), which
	// is exactly the value the lease must NOT treat as run-scoped.
	decScope types.ApprovalScope
	// seq orders the rows of one grant, newest last (requested_at DESC in the statement).
	seq int
	// decidedBy mirrors approvals.decided_by.
	decidedBy string
	// The policy stamp the row was raised under (policy_generation, policy_digest, policy_mcp_server).
	policyGen    int
	policyDigest string
	policyMCP    string
}

// fakeRunJTI is the id of the run token the fake run holds, and of an MCP sandbox's own control-plane token.
// A gated mint presents it through gateCtx.
const fakeRunJTI = "jti-fake-run-token"

// fakeRun is a run's policy state as the gate reads it. A run with no entry in fakeDB.runs has one generation
// (digest "d1"), no generation list, and an enforced start of it, so the gate passes under either choice of
// decision 9.
type fakeRun struct {
	gens []types.PolicyGeneration
	// startState is the state of the current generation's own start row; "" is no row.
	startState string
	// anyStart is whether the run has any start row.
	anyStart bool
	tokenJTI string
}

// fakeMCPRow is one run_mcp_sandboxes row of an MCP server key. A key with no entry in fakeDB.mcp has one row,
// ready, with a digest and cp_token_jti equal to fakeRunJTI.
type fakeMCPRow struct {
	state, digest, jti string
	// grants are the grant ids the sandbox row stores (run_mcp_sandboxes.grant_ids).
	grants []uuid.UUID
}

// gateCtx is the context of a gated mint from the run's own proxy: it carries the run token. The broker's gate
// reads it from the context, not from the caller claims (callerFor sets no jti).
func gateCtx(runID uuid.UUID) context.Context {
	return audit.WithPolicyToken(context.Background(), runID, fakeRunJTI)
}

// fakeDB models just enough of the grants/approvals tables for the broker's
// queries. It matches on substrings of the SQL the broker issues. The mint
// path is single-threaded per grant in practice, but we guard with a mutex.
type fakeDB struct {
	mu          sync.Mutex
	grants      map[uuid.UUID]*fakeGrant
	approvals   map[uuid.UUID]*fakeApproval
	revokedRuns map[uuid.UUID]bool
	auditRows   []auditRow // in-tx audit_events INSERTs (D29)
	// lockTimeoutSet records that the mint tx bounded its chain-lock wait
	// before taking the lock (db.AuditChainLockTimeout).
	lockTimeoutSet bool

	// readCommitted counts BeginReadCommitted calls — the fake's only way to
	// witness that the broker asked for the isolation pin at all.
	readCommitted int
	// stampsRuns makes the fake answer stampPolicyDigestTx's run read from the run it models, so rows carry its
	// policy stamp.
	stampsRuns bool
	// openTx is the number of transactions begun and not yet committed or rolled back.
	openTx int

	// runs overrides a run's policy state for the gate; mcp overrides an MCP server key's sandbox rows (an
	// empty slice is no row at all). A run or key not named gets the defaults on fakeRun and fakeMCPRow.
	runs map[uuid.UUID]*fakeRun
	mcp  map[string][]fakeMCPRow
	// beforeClose and beforeInsert run once, inside the statement they name and before it takes effect, as a
	// concurrent writer committing first would. They run with the fake's lock held: they only edit its maps.
	beforeClose, beforeInsert func()
	// journal makes Rollback undo what the rolled-back transaction closed, inserted and audited, so a test can prove
	// that a failed commit leaves nothing behind. Off, a rollback changes nothing (the fake's older behaviour).
	// failAudit is an action whose in-tx audit append fails.
	journal   bool
	failAudit string
	// beforeGrantJoin runs once, inside the first mint-time read of the grant and its approval, before it takes effect.
	beforeGrantJoin func()
	// stmts is the gate's statements in the order the broker issued them, one label each.
	stmts []string
	// nextSeq numbers the approvals rows.
	nextSeq int

	beginErr  error
	commitErr error
	// mintedErr fails MintedCredentials — RevokeRun's only input. Zero value
	// (nil) is the ordinary behaviour every other test sees.
	mintedErr error
	// sshWinnerAfter, when > 0, makes every once-per-run ssh_key read after
	// that many report a mint, as a concurrent winner committing between the
	// two mint transactions would. sshReads counts the reads.
	sshWinnerAfter, sshReads int
	// onCommit runs after a successful Commit — the SIEM test cancels the
	// request ctx here to model a client hanging up once the mint is durable.
	onCommit func()
}

// auditRow captures an in-tx INSERT INTO audit_events, recording whether it ran
// BEFORE the tx committed — the D29 atomicity property.
type auditRow struct {
	action, actor, outcome string
	actorType              types.ActorType
	preCommit              bool
	// runID mirrors the audit_events.run_id column the mint tx binds. The
	// MintedCredentials mirror below reads the run's mint rows off it, exactly
	// as mintedCredentialsSQL's audit half does.
	runID *uuid.UUID
	// target mirrors audit_events.target (the grant id on a mint row), which
	// the once-per-run ssh_key read matches on.
	target string
	// data is the marshalled Data column — the lease tests read the lease
	// marker off it, so the fake stores what the statement actually bound
	// rather than a re-derived guess.
	data string
	// prevHash and rowHash are the chain hashes the fake's audit_append hands back.
	prevHash, rowHash string
}

// auditEvents returns the in-tx audit rows of one action as events, in the order they were written.
func (db *fakeDB) auditEvents(action string) []types.AuditEvent {
	db.mu.Lock()
	defer db.mu.Unlock()
	var out []types.AuditEvent
	for _, r := range db.auditRows {
		if r.action == action {
			out = append(out, types.AuditEvent{Action: r.action, Actor: r.actor, ActorType: r.actorType, Outcome: r.outcome,
				Target: r.target, RunID: r.runID, Data: json.RawMessage(r.data), PrevHash: r.prevHash, RowHash: r.rowHash})
		}
	}
	return out
}

// mintAudits returns the credential.mint rows written on the tx.
func (db *fakeDB) mintAudits() []auditRow {
	db.mu.Lock()
	defer db.mu.Unlock()
	var out []auditRow
	for _, r := range db.auditRows {
		if r.action == "credential.mint" {
			out = append(out, r)
		}
	}
	return out
}

func newFakeDB() *fakeDB {
	return &fakeDB{
		grants:      map[uuid.UUID]*fakeGrant{},
		approvals:   map[uuid.UUID]*fakeApproval{},
		revokedRuns: map[uuid.UUID]bool{},
		runs:        map[uuid.UUID]*fakeRun{},
		mcp:         map[string][]fakeMCPRow{},
	}
}

// runOf is the fake run the gate reads.
func (db *fakeDB) runOf(runID uuid.UUID) *fakeRun {
	if r := db.runs[runID]; r != nil {
		return r
	}
	return &fakeRun{startState: string(types.ProxyStartEnforced), anyStart: true, tokenJTI: fakeRunJTI}
}

// approvalCurrent mirrors approval_policy_current for a credential row: an MCP row is current while its digest
// is the sandbox rows' digest, a run-proxy row while it names the run's current generation.
func (db *fakeDB) approvalCurrent(a *fakeApproval) bool {
	if a.policyMCP != "" {
		rows := db.mcpRows(a.policyMCP)
		for _, r := range rows {
			if r.digest != a.policyDigest {
				return false
			}
		}
		return a.policyDigest != "" && len(rows) > 0
	}
	st := types.RunPolicyState{Generations: db.runOf(a.runID).gens}
	return a.policyGen >= 1 && a.policyGen == st.CurrentGeneration()
}

func (db *fakeDB) mcpRows(key string) []fakeMCPRow {
	if rows, ok := db.mcp[key]; ok {
		return rows
	}
	return []fakeMCPRow{{state: "ready", digest: "mcp-d1", jti: fakeRunJTI}}
}

// stmtOrder returns the gate's statement labels recorded so far.
func (db *fakeDB) stmtOrder() []string {
	db.mu.Lock()
	defer db.mu.Unlock()
	return append([]string(nil), db.stmts...)
}

// BeginReadCommitted is the only transaction start on the TxBeginner seam; the
// fake has no isolation to model, so it records that the pin was asked for and
// hands back an ordinary fake tx.
func (db *fakeDB) BeginReadCommitted(_ context.Context) (Tx, error) {
	if db.beginErr != nil {
		return nil, db.beginErr
	}
	db.mu.Lock()
	db.readCommitted++
	db.openTx++
	db.mu.Unlock()
	return &fakeTx{db: db}, nil
}

// MintedCredentials is the TxBeginner bulk read RevokeRun's audit cascade uses.
// It mirrors mintedCredentialsSQL: the approvals burn UNION the run's successful
// credential.mint audit rows, de-duplicated by jti, each carrying its grant kind.
// The audit half is what makes an AUTO-MINTED credential (no approvals row exists
// at all) and a leased git_pat's 2nd..Nth mint visible to the cascade.
func (db *fakeDB) MintedCredentials(_ context.Context, runID uuid.UUID) ([]MintedCredential, error) {
	db.mu.Lock()
	defer db.mu.Unlock()
	if db.mintedErr != nil {
		return nil, db.mintedErr
	}
	kindOf := func(grantID uuid.UUID) string {
		if g := db.grants[grantID]; g != nil {
			return string(g.spec.Kind)
		}
		return ""
	}
	seen := map[string]bool{}
	var out []MintedCredential
	add := func(jti, kind string) {
		if jti == "" || seen[jti] {
			return
		}
		seen[jti] = true
		out = append(out, MintedCredential{JTI: jti, Kind: kind})
	}
	for _, a := range db.approvals {
		if a.runID == runID && a.kind == "credential" && a.mintedJTI != "" {
			add(a.mintedJTI, kindOf(a.grantID))
		}
	}
	for _, r := range db.auditRows {
		if r.action != "credential.mint" || r.outcome != "success" || r.runID == nil || *r.runID != runID {
			continue
		}
		var d struct {
			JTI     string `json:"jti"`
			GrantID string `json:"grant_id"`
		}
		if err := json.Unmarshal([]byte(r.data), &d); err != nil {
			continue
		}
		gid, err := uuid.Parse(d.GrantID)
		if err != nil {
			add(d.JTI, "")
			continue
		}
		add(d.JTI, kindOf(gid))
	}
	return out, nil
}

type fakeTx struct {
	db        *fakeDB
	committed bool
	ended     bool
	undo      []func() // run newest first by a Rollback, when db.journal
}

// end counts the transaction as over, once.
func (tx *fakeTx) end() {
	tx.db.mu.Lock()
	defer tx.db.mu.Unlock()
	if !tx.ended {
		tx.ended = true
		tx.db.openTx--
	}
}

func (tx *fakeTx) Commit(_ context.Context) error {
	if tx.db.commitErr != nil {
		return tx.db.commitErr
	}
	tx.end()
	tx.committed = true
	if tx.db.onCommit != nil {
		tx.db.onCommit()
	}
	return nil
}
func (tx *fakeTx) Rollback(_ context.Context) error {
	tx.end()
	if tx.committed || !tx.db.journal {
		return nil
	}
	tx.db.mu.Lock()
	defer tx.db.mu.Unlock()
	for i := len(tx.undo) - 1; i >= 0; i-- {
		tx.undo[i]()
	}
	tx.undo = nil
	return nil
}

func (tx *fakeTx) QueryRow(_ context.Context, sql string, args ...any) Row {
	tx.db.mu.Lock()
	defer tx.db.mu.Unlock()
	switch {
	case strings.Contains(sql, "policy_generations") && strings.Contains(sql, "FOR SHARE"):
		// raiseStampTx's locked run read: policy_digest, policy_generations, token_jti, token_prev_jti.
		tx.db.stmts = append(tx.db.stmts, "run")
		runID := args[0].(uuid.UUID)
		r := tx.db.runOf(runID)
		gens, _ := json.Marshal(append([]types.PolicyGeneration{}, r.gens...))
		return runGateRow{gens: gens, jti: r.tokenJTI}

	case strings.Contains(sql, "SELECT unit_id FROM agent_runs"):
		// insertPendingApproval's profile read, only when notifications are on: the fake run has no unit.
		return errRow{errNoRow}

	case strings.Contains(sql, "policy_digest, policy_generations"):
		// stampPolicyDigestTx stamps a row with the run's policy; the fake holds none unless stampsRuns says to answer
		// the run it models.
		if !tx.db.stampsRuns {
			return errRow{errNoRow}
		}
		r := tx.db.runOf(args[0].(uuid.UUID))
		gens, _ := json.Marshal(append([]types.PolicyGeneration{}, r.gens...))
		return runGateRow{gens: gens, jti: r.tokenJTI}

	case strings.Contains(sql, "EXISTS (SELECT 1 FROM run_proxy_starts"):
		tx.db.stmts = append(tx.db.stmts, "starts-any")
		return boolRow{v: tx.db.runOf(args[0].(uuid.UUID)).anyStart}

	case strings.Contains(sql, "FROM run_proxy_starts"):
		// the current generation's own start row: args[0]=runID, args[1]=generation
		tx.db.stmts = append(tx.db.stmts, "start")
		r := tx.db.runOf(args[0].(uuid.UUID))
		if r.startState == "" {
			return errRow{errNoRow}
		}
		return stringRow{v: r.startState}

	case strings.Contains(sql, "FROM run_mcp_sandboxes") && strings.Contains(sql, "ANY(grant_ids)"):
		// mcpHoldsGrantSQL: args[0]=runID, args[1]=server key ('' for any server), args[2]=grant id
		tx.db.stmts = append(tx.db.stmts, "mcp-grants")
		keys := []string{args[1].(string)}
		if keys[0] == "" {
			keys = keys[:0]
			for k := range tx.db.mcp {
				keys = append(keys, k)
			}
		}
		for _, k := range keys {
			for _, r := range tx.db.mcpRows(k) {
				if slices.Contains(r.grants, args[2].(uuid.UUID)) {
					return boolRow{v: true}
				}
			}
		}
		return boolRow{v: false}

	case strings.Contains(sql, "FROM run_mcp_sandboxes") && strings.Contains(sql, "FOR SHARE"):
		// mcpRaiseStampTx: args[0]=runID, args[1]=server key, args[2]=the presenting jti. The aggregate is the
		// statement's own: every row ready, the lowest and highest digest, every row's jti is the presenting one.
		tx.db.stmts = append(tx.db.stmts, "mcp")
		return mcpGateRow{rows: tx.db.mcpRows(args[1].(string)), jti: args[2].(string)}

	case strings.Contains(sql, "FROM credential_grants g"):
		// selectGrantApprovalForUpdate: args[0]=grantID, args[1]=approvalHint
		if h := tx.db.beforeGrantJoin; h != nil {
			tx.db.beforeGrantJoin = nil
			h()
		}
		grantID := args[0].(uuid.UUID)
		g := tx.db.grants[grantID]
		if g == nil {
			return errRow{errNoRow}
		}
		var ap *fakeApproval
		for _, a := range tx.db.approvals {
			if a.grantID == grantID && a.kind == "credential" {
				if args[1] == nil || a.id == args[1].(uuid.UUID) {
					ap = a
					break
				}
			}
		}
		row := &grantJoinRow{g: g, grantID: grantID, ap: ap}
		// The stamp columns are read off the statement text, as every predicate here is.
		if ap != nil && strings.Contains(sql, "approval_policy_current(a.run_id") {
			row.stamped, row.current = true, tx.db.approvalCurrent(ap)
			row.closed = ap.state == types.ApprovalCancelled && ap.decidedBy == "system" && ap.reason == "policy_changed"
		}
		return row

	case strings.Contains(sql, "FROM credential_grants WHERE id"):
		// loadGrant: args[0]=grantID
		grantID := args[0].(uuid.UUID)
		g := tx.db.grants[grantID]
		if g == nil {
			return errRow{errNoRow}
		}
		return &loadGrantRow{g: g}

	case strings.Contains(sql, "json_agg(t ORDER BY t.requested_at DESC, t.id DESC)"):
		// selectLiveCredentialApprovals: the grant's live approvals, newest first, as one JSON array. The predicates
		// are read off the statement text, as the single-row lookup's are.
		skipExpired := strings.Contains(sql, "state <> 'EXPIRED'")
		skipPolicyClose := strings.Contains(sql, "state = 'CANCELLED' AND decided_by = 'system' AND reason = 'policy_changed'")
		var live []*fakeApproval
		for _, a := range tx.db.approvals {
			if a.grantID != args[0].(uuid.UUID) || a.kind != "credential" ||
				(skipExpired && a.state == types.ApprovalExpired) ||
				(skipPolicyClose && a.state == types.ApprovalCancelled && a.decidedBy == "system" && a.reason == "policy_changed") {
				continue
			}
			live = append(live, a)
		}
		slices.SortFunc(live, func(x, y *fakeApproval) int { return y.seq - x.seq })
		if len(live) > 65 {
			live = live[:65]
		}
		type histRow struct {
			ID             uuid.UUID           `json:"id"`
			State          types.ApprovalState `json:"state"`
			RequestedScope json.RawMessage     `json:"requested_scope"`
			MintedJTI      string              `json:"minted_jti"`
			Reason         string              `json:"reason"`
			Current        bool                `json:"is_current"`
			MCP            string              `json:"mcp"`
			Unstamped      bool                `json:"unstamped"`
			DecisionScope  types.ApprovalScope `json:"decision_scope"`
		}
		rows := make([]histRow, 0, len(live))
		for _, a := range live {
			rows = append(rows, histRow{a.id, a.state, a.scope, a.mintedJTI, a.reason, tx.db.approvalCurrent(a), a.policyMCP,
				a.policyGen == 0 && a.policyDigest == "" && a.policyMCP == "", a.decScope})
		}
		out, _ := json.Marshal(rows)
		return stringRow{v: string(out)}

	case strings.Contains(sql, "UPDATE approvals SET state = 'CANCELLED'") && strings.Contains(sql, "RETURNING id"):
		// closeStaleCredentialHistory: args[0]=grant id, args[1]=the raiser's MCP key, args[2]=the approval ids. The
		// statement's predicates are the single close's, for each named row: PENDING (or a run-scoped APPROVED
		// lease, when the text says so) of the raiser's subject or unstamped, whose stamp is not current.
		tx.db.stmts = append(tx.db.stmts, "close")
		if h := tx.db.beforeClose; h != nil {
			tx.db.beforeClose = nil
			h()
		}
		var got []string
		for _, id := range args[2].([]string) {
			a := tx.db.approvals[uuid.MustParse(id)]
			if a == nil || a.grantID != args[0].(uuid.UUID) || a.kind != "credential" {
				continue
			}
			moves := a.state == types.ApprovalPending ||
				(strings.Contains(sql, "state = 'APPROVED' AND decision_scope = 'run'") && a.state == types.ApprovalApproved && a.decScope == types.ScopeRun)
			unstamped := a.policyGen == 0 && a.policyDigest == "" && a.policyMCP == ""
			if !moves || !(a.policyMCP == args[1].(string) || unstamped) || tx.db.approvalCurrent(a) {
				continue
			}
			before := *a
			tx.undo = append(tx.undo, func() { *a = before })
			a.state, a.decidedBy, a.reason = types.ApprovalCancelled, "system", "policy_changed"
			got = append(got, id)
		}
		return stringsRow{v: got}

	case strings.Contains(sql, "FROM approvals") && strings.Contains(sql, "grant_id = $1"):
		// ensureApproval select: args[0]=grantID. The `state <> 'EXPIRED'`
		// filter is read OFF THE QUERY TEXT, never hardcoded: a fake that
		// applies a predicate the real statement does not carry passes either
		// way, which is exactly how this lane went hollow —
		// TestMintForGrant_ExpiredApproval_ReRaisesPending stayed green with
		// the predicate deleted from sql.go, leaving only the
		// WARDYN_TEST_PG-gated twin to catch it.
		// The same holds for the skipped close for a changed policy, and for the newest-first order.
		tx.db.stmts = append(tx.db.stmts, "approvals")
		skipExpired := strings.Contains(sql, "state <> 'EXPIRED'")
		skipPolicyClose := strings.Contains(sql, "state = 'CANCELLED' AND decided_by = 'system' AND reason = 'policy_changed'")
		grantID := args[0].(uuid.UUID)
		var newest *fakeApproval
		for _, a := range tx.db.approvals {
			if a.grantID != grantID || a.kind != "credential" {
				continue
			}
			if skipExpired && a.state == types.ApprovalExpired {
				continue
			}
			if skipPolicyClose && a.state == types.ApprovalCancelled && a.decidedBy == "system" && a.reason == "policy_changed" {
				continue
			}
			if newest == nil || a.seq > newest.seq {
				newest = a
			}
		}
		if newest == nil {
			return errRow{errNoRow}
		}
		return &ensureApprovalRow{a: newest, current: tx.db.approvalCurrent(newest)}

	case strings.Contains(sql, "identity_revocations"):
		// runRevoked: args[0]=runID; EXISTS(...) always returns one bool row.
		runID := args[0].(uuid.UUID)
		return boolRow{v: tx.db.revokedRuns[runID]}

	case strings.Contains(sql, "FROM audit_events") && strings.Contains(sql, "target = $2"):
		// sshKeyMintedSQL: args[0]=runID, args[1]=grant id text. The predicate
		// is the statement's own: the run's credential.mint success rows.
		runID, target := args[0].(uuid.UUID), args[1].(string)
		tx.db.sshReads++
		if tx.db.sshWinnerAfter > 0 && tx.db.sshReads > tx.db.sshWinnerAfter {
			return boolRow{v: true}
		}
		for _, r := range tx.db.auditRows {
			if r.action == "credential.mint" && r.outcome == "success" && r.runID != nil && *r.runID == runID && r.target == target {
				return boolRow{v: true}
			}
		}
		return boolRow{v: false}

	case strings.Contains(sql, "FROM audit_append"):
		// D29 in-tx mint audit, written through the audit_append function (0111). args: id, time,
		// run_id, actor_type, actor, action, target, outcome, source_ip, data. Record preCommit so
		// the atomicity test can prove it rode the tx rather than a separate post-commit connection.
		if tx.db.failAudit != "" && args[5].(string) == tx.db.failAudit {
			return errRow{errors.New("fake: audit_append failed")}
		}
		runID, _ := args[2].(*uuid.UUID)
		n := len(tx.db.auditRows)
		tx.undo = append(tx.undo, func() { tx.db.auditRows = tx.db.auditRows[:n] })
		prev := "genesis"
		if n > 0 {
			prev = tx.db.auditRows[n-1].rowHash
		}
		tx.db.auditRows = append(tx.db.auditRows, auditRow{
			prevHash:  prev,
			rowHash:   fmt.Sprintf("row-hash-%d", n+1),
			runID:     runID,
			actorType: types.ActorType(args[3].(string)),
			actor:     args[4].(string),
			action:    args[5].(string),
			target:    args[6].(string),
			outcome:   args[7].(string),
			preCommit: !tx.committed,
			data:      string(args[9].([]byte)),
		})
		last := tx.db.auditRows[len(tx.db.auditRows)-1]
		return appendRow{seq: int64(len(tx.db.auditRows)), prev: last.prevHash, row: last.rowHash}
	}
	return errRow{errors.New("fakeTx: unhandled query: " + sql)}
}

func (tx *fakeTx) Exec(_ context.Context, sql string, args ...any) (int64, error) {
	tx.db.mu.Lock()
	defer tx.db.mu.Unlock()
	switch {
	case strings.Contains(sql, "SET LOCAL lock_timeout"):
		// The bound insertAuditEventTx puts on the chain-lock wait before taking
		// it (db.AuditChainLockTimeout). Nothing to model here either — the fake
		// never blocks — but it is recorded so the atomicity test below can prove
		// the bound is issued ON THE MINT TX and not on some other connection,
		// where SET LOCAL would silently bind nothing.
		tx.db.lockTimeoutSet = true
		return 0, nil
	case strings.Contains(sql, "approval_notify:"):
		// notify.BudgetLockSQL: the run's notification budget lock, taken before the gate.
		tx.db.stmts = append(tx.db.stmts, "budget-lock")
		return 0, nil
	case strings.Contains(sql, "pg_advisory_xact_lock"):
		// The audit hash-chain lock insertAuditEventTx takes before its INSERT
		// (migration 0047). Nothing to model: the fake is single-threaded, so
		// there is no concurrency for the lock to serialize — it just must not
		// fall through to the unhandled-exec error below.
		return 0, nil
	case strings.Contains(sql, "UPDATE approvals SET minted_jti"):
		// args[0]=jti, args[1]=approvalID. Mirror the conditional UPDATE's
		// rows-affected: 1 when this call wins the single-use write, 0 when
		// minted_jti was already set (a concurrent mint won the race).
		jti := args[0].(string)
		apID := args[1].(uuid.UUID)
		if a := tx.db.approvals[apID]; a != nil && a.mintedJTI == "" {
			a.mintedJTI = jti
			return 1, nil
		}
		return 0, nil
	case strings.Contains(sql, "SET state = 'CANCELLED'") && strings.Contains(sql, "reason = 'policy_changed'"):
		// closeStaleCredentialApproval: args[0]=approval id, args[1]=the subject's MCP key. The compare-and-set
		// moves a PENDING row of that subject whose stamp is not current, and nothing else.
		tx.db.stmts = append(tx.db.stmts, "close")
		if h := tx.db.beforeClose; h != nil {
			tx.db.beforeClose = nil
			h()
		}
		a := tx.db.approvals[args[0].(uuid.UUID)]
		moves := a != nil && (a.state == types.ApprovalPending ||
			(strings.Contains(sql, "state = 'APPROVED' AND decision_scope = 'run'") && a.state == types.ApprovalApproved && a.decScope == types.ScopeRun))
		if !moves || a.policyMCP != args[1].(string) || tx.db.approvalCurrent(a) {
			return 0, nil
		}
		before := *a
		tx.undo = append(tx.undo, func() { *a = before })
		a.state, a.decidedBy, a.reason = types.ApprovalCancelled, "system", "policy_changed"
		return 1, nil
	case strings.Contains(sql, "INSERT INTO approvals"):
		// args: id, run_id, grant_id, requested_scope, policy_generation, policy_digest, policy_mcp_server.
		// ON CONFLICT (grant_id) WHERE PENDING DO NOTHING: a grant's PENDING row loses the insert.
		tx.db.stmts = append(tx.db.stmts, "insert")
		if h := tx.db.beforeInsert; h != nil {
			tx.db.beforeInsert = nil
			h()
		}
		id := args[0].(uuid.UUID)
		runID := args[1].(uuid.UUID)
		grantID := args[2].(uuid.UUID)
		scope := args[3].([]byte)
		for _, a := range tx.db.approvals {
			if a.grantID == grantID && a.kind == "credential" && a.state == types.ApprovalPending {
				return 0, nil
			}
		}
		tx.db.nextSeq++
		tx.undo = append(tx.undo, func() { delete(tx.db.approvals, id) })
		tx.db.approvals[id] = &fakeApproval{
			id: id, runID: runID, grantID: grantID, kind: "credential",
			scope: json.RawMessage(scope), state: types.ApprovalPending, seq: tx.db.nextSeq,
			policyGen: args[4].(int), policyDigest: args[5].(string), policyMCP: args[6].(string),
		}
		return 1, nil
	}
	return 0, errors.New("fakeTx: unhandled exec: " + sql)
}

type errRow struct{ err error }

func (r errRow) Scan(...any) error { return r.err }

// appendRow answers audit_append's seq, prev_hash and row_hash.
type appendRow struct {
	seq       int64
	prev, row string
}

func (r appendRow) Scan(dest ...any) error {
	*dest[0].(*int64) = r.seq
	*dest[1].(*string) = r.prev
	*dest[2].(*string) = r.row
	return nil
}

type boolRow struct{ v bool }

func (r boolRow) Scan(dest ...any) error {
	*dest[0].(*bool) = r.v
	return nil
}

type grantJoinRow struct {
	g       *fakeGrant
	grantID uuid.UUID
	ap      *fakeApproval
	// stamped is whether the statement selected the policy columns; current and closed are their values.
	stamped, current, closed bool
}

// Scan mirrors selectGrantApprovalForUpdate's dest order:
// g.id, g.run_id, g.spec, a.id, a.run_id, a.state, a.requested_scope,
// a.minted_jti, a.decision_scope, then (stamped) a.policy_mcp_server, the stamp's currency, the system's close
func (r *grantJoinRow) Scan(dest ...any) error {
	*dest[0].(*uuid.UUID) = r.grantID
	*dest[1].(*uuid.UUID) = r.g.runID
	spec, _ := json.Marshal(r.g.spec)
	*dest[2].(*[]byte) = spec
	if r.ap != nil {
		*dest[3].(**uuid.UUID) = &r.ap.id
		*dest[4].(**uuid.UUID) = &r.ap.runID
		st := string(r.ap.state)
		*dest[5].(**string) = &st
		*dest[6].(*[]byte) = []byte(r.ap.scope)
		mj := r.ap.mintedJTI
		*dest[7].(**string) = &mj
		ds := string(r.ap.decScope)
		*dest[8].(**string) = &ds
		if r.stamped {
			mcp := r.ap.policyMCP
			*dest[9].(**string) = &mcp
			*dest[10].(**bool) = &r.current
			*dest[11].(**bool) = &r.closed
		}
	}
	return nil
}

type loadGrantRow struct{ g *fakeGrant }

func (r *loadGrantRow) Scan(dest ...any) error {
	*dest[0].(*uuid.UUID) = r.g.runID
	spec, _ := json.Marshal(r.g.spec)
	*dest[1].(*[]byte) = spec
	return nil
}

type stringRow struct{ v string }

func (r stringRow) Scan(dest ...any) error {
	*dest[0].(*string) = r.v
	return nil
}

// runGateRow answers raiseStampTx's locked run read: digest, generations, token_jti, token_prev_jti.
type runGateRow struct {
	gens []byte
	jti  string
}

func (r runGateRow) Scan(dest ...any) error {
	*dest[0].(*string) = "d1"
	*dest[1].(*[]byte) = r.gens
	*dest[2].(*string) = r.jti
	*dest[3].(*string) = ""
	return nil
}

// mcpGateRow answers mcpRaiseStampTx's aggregate: count, every row ready, lowest and highest digest, every row's jti.
type mcpGateRow struct {
	rows []fakeMCPRow
	jti  string
}

func (r mcpGateRow) Scan(dest ...any) error {
	ready, own := len(r.rows) > 0, len(r.rows) > 0
	var lo, hi string
	for i, row := range r.rows {
		ready = ready && row.state == "ready"
		own = own && row.jti == r.jti
		if i == 0 || row.digest < lo {
			lo = row.digest
		}
		if i == 0 || row.digest > hi {
			hi = row.digest
		}
	}
	*dest[0].(*int) = len(r.rows)
	*dest[1].(*bool) = ready
	*dest[2].(*string) = lo
	*dest[3].(*string) = hi
	*dest[4].(*bool) = own
	return nil
}

// stringsRow answers a text[] column.
type stringsRow struct{ v []string }

func (r stringsRow) Scan(dest ...any) error {
	*dest[0].(*[]string) = r.v
	return nil
}

type ensureApprovalRow struct {
	a       *fakeApproval
	current bool
}

// Scan mirrors ensureApproval's dest: id, state, requested_scope, minted_jti, reason, current, the subject's
// MCP key, wholly unstamped, the raw decision scope
func (r *ensureApprovalRow) Scan(dest ...any) error {
	*dest[0].(*uuid.UUID) = r.a.id
	*dest[1].(*types.ApprovalState) = r.a.state
	*dest[2].(*json.RawMessage) = r.a.scope
	*dest[3].(*string) = r.a.mintedJTI
	*dest[4].(*string) = r.a.reason
	*dest[5].(*bool) = r.current
	*dest[6].(*string) = r.a.policyMCP
	*dest[7].(*bool) = r.a.policyGen == 0 && r.a.policyDigest == "" && r.a.policyMCP == ""
	*dest[8].(*types.ApprovalScope) = r.a.decScope
	return nil
}

type fakeAudit struct {
	mu     sync.Mutex
	events []types.AuditEvent
	// failAction / failErr make Record fail for ONE action, so a test can prove
	// a best-effort emitter keeps going past a sink failure without breaking the
	// mint path that runs first. Zero values (empty/nil) never fail anything.
	failAction string
	failErr    error
	// failed counts records the hook rejected — the only way to witness that a
	// best-effort emitter kept ATTEMPTING past a sink failure.
	failed int
}

func (a *fakeAudit) Record(_ context.Context, ev types.AuditEvent) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.failAction != "" && ev.Action == a.failAction {
		a.failed++
		return a.failErr
	}
	a.events = append(a.events, ev)
	return nil
}
func (a *fakeAudit) byAction(action string) []types.AuditEvent {
	a.mu.Lock()
	defer a.mu.Unlock()
	var out []types.AuditEvent
	for _, e := range a.events {
		if e.Action == action {
			out = append(out, e)
		}
	}
	return out
}

// ---- helpers -------------------------------------------------------------

func githubGrantSpec(t *testing.T, requiresApproval bool) types.GrantSpec {
	t.Helper()
	scope, _ := json.Marshal(githubScope{
		Repos:       []string{"acme/widgets"},
		Permissions: map[string]string{"contents": "write", "pull_requests": "write"},
	})
	return types.GrantSpec{Kind: types.GrantGitHubToken, Scope: scope, RequiresApproval: requiresApproval, TTLSeconds: 600}
}

func newTestBroker(t *testing.T) (*Broker, *fakeDB, *fakeAudit, *FakeGitHubMinter) {
	t.Helper()
	db := newFakeDB()
	au := &fakeAudit{}
	gh := &FakeGitHubMinter{Token: "ghs_fixed"}
	b := New(db, nil, au, nil, gh)
	return b, db, au, gh
}

func seedGrant(db *fakeDB, runID uuid.UUID, spec types.GrantSpec) uuid.UUID {
	gid := uuid.New()
	db.grants[gid] = &fakeGrant{runID: runID, spec: spec}
	return gid
}

func seedApproval(db *fakeDB, runID, grantID uuid.UUID, scope json.RawMessage, state types.ApprovalState) uuid.UUID {
	// The schema holds one PENDING credential row per grant, whatever its generation (approvals_pending_credential_uniq).
	// A fixture the database would refuse is a fixture that proves nothing.
	if state == types.ApprovalPending {
		for _, a := range db.approvals {
			if a.grantID == grantID && a.kind == "credential" && a.state == types.ApprovalPending {
				panic("fixture: a second PENDING credential approval for one grant; approvals_pending_credential_uniq refuses it")
			}
		}
	}
	aid := uuid.New()
	db.nextSeq++
	// Raised under the fake run's one generation, which is the current one.
	db.approvals[aid] = &fakeApproval{id: aid, runID: runID, grantID: grantID, kind: "credential", scope: scope, state: state,
		seq: db.nextSeq, policyGen: 1, policyDigest: "d1"}
	return aid
}

func callerFor(runID uuid.UUID) *identity.Claims {
	return &identity.Claims{RunID: runID, SPIFFEID: spiffeForRun(defaultTrustDomain, runID)}
}

// ---- tests ---------------------------------------------------------------

func TestMintForGrant_ApprovedHappyPath_WritesJTI(t *testing.T) {
	b, db, au, gh := newTestBroker(t)
	runID := uuid.New()
	spec := githubGrantSpec(t, true)
	gid := seedGrant(db, runID, spec)
	aid := seedApproval(db, runID, gid, spec.Scope, types.ApprovalApproved)

	minted, err := b.MintForGrant(gateCtx(runID), callerFor(runID), gid)
	if err != nil {
		t.Fatalf("MintForGrant: %v", err)
	}
	if minted.Token != "ghs_fixed" {
		t.Fatalf("token = %q, want ghs_fixed", minted.Token)
	}
	if minted.JTI == "" {
		t.Fatal("expected non-empty jti")
	}
	if got := db.approvals[aid].mintedJTI; got != minted.JTI {
		t.Fatalf("minted_jti written = %q, want %q (same-tx write)", got, minted.JTI)
	}
	// Branch confinement namespace recorded.
	wantNS := "wardyn/" + runID.String() + "/*"
	if minted.Metadata["branch_namespace"] != wantNS {
		t.Fatalf("branch_namespace = %q, want %q", minted.Metadata["branch_namespace"], wantNS)
	}
	// Audit: one successful credential.mint with agent attribution, written
	// IN-TX (D29) — not through the post-commit recorder. _ = au: the success
	// event no longer flows through it (only DENIED/FAILURE do).
	mints := db.mintAudits()
	if len(mints) != 1 || mints[0].outcome != "success" {
		t.Fatalf("expected 1 successful in-tx credential.mint, got %+v", mints)
	}
	if !mints[0].preCommit {
		t.Fatal("mint audit not written before commit — not atomic with the minted_jti burn (D29)")
	}
	if mints[0].actorType != types.ActorAgent || mints[0].actor != spiffeForRun(defaultTrustDomain, runID) {
		t.Fatalf("audit actor = %s/%s, want agent/%s", mints[0].actorType, mints[0].actor, spiffeForRun(defaultTrustDomain, runID))
	}
	if got := au.byAction("credential.mint"); len(got) != 0 {
		t.Fatalf("success mint must not also go through the post-commit recorder (double durable write): %+v", got)
	}
	// github minter received clamped perms including metadata:read.
	if gh.LastPermissions["metadata"] != "read" {
		t.Fatalf("expected metadata:read in clamped perms, got %v", gh.LastPermissions)
	}
}

func TestMintForGrant_PendingApproval(t *testing.T) {
	b, db, _, _ := newTestBroker(t)
	runID := uuid.New()
	spec := githubGrantSpec(t, true)
	gid := seedGrant(db, runID, spec)
	seedApproval(db, runID, gid, spec.Scope, types.ApprovalPending)

	_, err := b.MintForGrant(gateCtx(runID), callerFor(runID), gid)
	var pend ErrApprovalPending
	if !errors.As(err, &pend) {
		t.Fatalf("want ErrApprovalPending, got %v", err)
	}
	if pend.ApprovalID == uuid.Nil {
		t.Fatal("ErrApprovalPending missing approval id")
	}
}

func TestMintForGrant_NoApprovalYet_CreatesPending(t *testing.T) {
	b, db, _, _ := newTestBroker(t)
	runID := uuid.New()
	spec := githubGrantSpec(t, true)
	gid := seedGrant(db, runID, spec)

	_, err := b.MintForGrant(gateCtx(runID), callerFor(runID), gid)
	var pend ErrApprovalPending
	if !errors.As(err, &pend) {
		t.Fatalf("want ErrApprovalPending, got %v", err)
	}
	// A PENDING approval should now exist with requested_scope == grant scope.
	if len(db.approvals) != 1 {
		t.Fatalf("expected 1 created approval, got %d", len(db.approvals))
	}
	for _, a := range db.approvals {
		if a.state != types.ApprovalPending {
			t.Fatalf("created approval state = %s, want PENDING", a.state)
		}
		if !jsonScopeEqual(a.scope, spec.Scope) {
			t.Fatalf("created approval scope != grant scope")
		}
	}
}

// The approval sweeper expires a stale PENDING approval. The next
// mint attempt must raise a FRESH PENDING request (a human can still decide it)
// — not re-find the swept row forever and return ErrApprovalDenied, which
// wedged the run permanently with nothing left in the queue to approve.
func TestMintForGrant_ExpiredApproval_ReRaisesPending(t *testing.T) {
	b, db, _, _ := newTestBroker(t)
	runID := uuid.New()
	spec := githubGrantSpec(t, true)
	gid := seedGrant(db, runID, spec)
	swept := seedApproval(db, runID, gid, spec.Scope, types.ApprovalExpired)
	db.approvals[swept].reason = "stale"

	_, err := b.MintForGrant(gateCtx(runID), callerFor(runID), gid)
	var pend ErrApprovalPending
	if !errors.As(err, &pend) {
		t.Fatalf("want ErrApprovalPending after an expiry sweep, got %v", err)
	}
	if pend.ApprovalID == swept {
		t.Fatal("re-raised the SWEPT approval id; want a new PENDING row")
	}
	fresh := db.approvals[pend.ApprovalID]
	if fresh == nil || fresh.state != types.ApprovalPending {
		t.Fatalf("approval %s not PENDING: %+v", pend.ApprovalID, fresh)
	}
	if !jsonScopeEqual(fresh.scope, spec.Scope) {
		t.Fatal("re-raised approval scope != grant scope")
	}
	// The swept row is left alone — the expiry stays on the record.
	if db.approvals[swept].state != types.ApprovalExpired {
		t.Fatalf("swept approval state = %s, want EXPIRED", db.approvals[swept].state)
	}
}

func TestMintForGrant_Denied(t *testing.T) {
	b, db, _, _ := newTestBroker(t)
	runID := uuid.New()
	spec := githubGrantSpec(t, true)
	gid := seedGrant(db, runID, spec)
	aid := seedApproval(db, runID, gid, spec.Scope, types.ApprovalDenied)
	db.approvals[aid].reason = "policy"

	_, err := b.MintForGrant(gateCtx(runID), callerFor(runID), gid)
	var denied ErrApprovalDenied
	if !errors.As(err, &denied) {
		t.Fatalf("want ErrApprovalDenied, got %v", err)
	}
}

func TestMintForGrant_ScopeMismatch(t *testing.T) {
	b, db, au, _ := newTestBroker(t)
	runID := uuid.New()
	spec := githubGrantSpec(t, true)
	gid := seedGrant(db, runID, spec)
	// Approval scope differs from grant scope: simulate scope widening attempt.
	widened, _ := json.Marshal(githubScope{
		Repos:       []string{"acme/widgets", "acme/secrets"},
		Permissions: map[string]string{"contents": "write"},
	})
	seedApproval(db, runID, gid, widened, types.ApprovalApproved)

	_, err := b.MintForGrant(gateCtx(runID), callerFor(runID), gid)
	if !errors.Is(err, ErrScopeMismatch) {
		t.Fatalf("want ErrScopeMismatch, got %v", err)
	}
	// A denied mint audit event should have been emitted.
	mints := au.byAction("credential.mint")
	if len(mints) != 1 || mints[0].Outcome != "denied" {
		t.Fatalf("expected 1 denied credential.mint, got %+v", mints)
	}
}

func TestMintForGrant_DoubleMintBlocked(t *testing.T) {
	b, db, _, gh := newTestBroker(t)
	runID := uuid.New()
	spec := githubGrantSpec(t, true)
	gid := seedGrant(db, runID, spec)
	seedApproval(db, runID, gid, spec.Scope, types.ApprovalApproved)

	if _, err := b.MintForGrant(gateCtx(runID), callerFor(runID), gid); err != nil {
		t.Fatalf("first mint: %v", err)
	}
	_, err := b.MintForGrant(gateCtx(runID), callerFor(runID), gid)
	if !errors.Is(err, ErrAlreadyMinted) {
		t.Fatalf("second mint: want ErrAlreadyMinted, got %v", err)
	}
	if gh.Calls != 1 {
		t.Fatalf("github minter called %d times, want 1 (single-use)", gh.Calls)
	}
}

func TestMintForGrant_CloudSTS_RequiresSPIRE(t *testing.T) {
	b, db, au, _ := newTestBroker(t)
	runID := uuid.New()
	spec := types.GrantSpec{Kind: types.GrantCloudSTS, Scope: json.RawMessage(`{"role":"x"}`), RequiresApproval: false}
	gid := seedGrant(db, runID, spec)

	_, err := b.MintForGrant(context.Background(), callerFor(runID), gid)
	if !errors.Is(err, ErrRequiresSPIRE) {
		t.Fatalf("want ErrRequiresSPIRE, got %v", err)
	}
	mints := au.byAction("credential.mint")
	if len(mints) != 1 || mints[0].Outcome != "denied" {
		t.Fatalf("expected 1 denied credential.mint for cloud_sts, got %+v", mints)
	}
}

// TestMintForGrant_RevokedRun_FailsClosed proves the kill-switch/mint coupling:
// once the run is in identity_revocations (RevokeRun committed), the in-tx
// revocation check refuses the mint with ErrRunRevoked, no token is minted, and
// a denied credential.mint is audited — even for an otherwise-APPROVED grant.
func TestMintForGrant_RevokedRun_FailsClosed(t *testing.T) {
	b, db, au, gh := newTestBroker(t)
	runID := uuid.New()
	spec := githubGrantSpec(t, true)
	gid := seedGrant(db, runID, spec)
	seedApproval(db, runID, gid, spec.Scope, types.ApprovalApproved)
	db.revokedRuns[runID] = true // kill-switch cascade recorded the revocation

	_, err := b.MintForGrant(gateCtx(runID), callerFor(runID), gid)
	if !errors.Is(err, ErrRunRevoked) {
		t.Fatalf("want ErrRunRevoked, got %v", err)
	}
	if gh.Calls != 0 {
		t.Fatalf("github minter called %d times, want 0 (revoked run must not mint)", gh.Calls)
	}
	mints := au.byAction("credential.mint")
	if len(mints) != 1 || mints[0].Outcome != "denied" {
		t.Fatalf("expected 1 denied credential.mint, got %+v", mints)
	}
}

func TestMintForGrant_RunMismatch(t *testing.T) {
	b, db, _, _ := newTestBroker(t)
	ownerRun := uuid.New()
	spec := githubGrantSpec(t, true)
	gid := seedGrant(db, ownerRun, spec)

	other := uuid.New()
	_, err := b.MintForGrant(context.Background(), callerFor(other), gid)
	if !errors.Is(err, ErrRunMismatch) {
		t.Fatalf("want ErrRunMismatch, got %v", err)
	}
}

func TestMintForGrant_AutoMint_APIKey_InjectionRuleNoSecret(t *testing.T) {
	b, db, au, _ := newTestBroker(t)
	runID := uuid.New()
	scope, _ := json.Marshal(apiKeyScope{Host: "api.example.com", Header: "Authorization", Format: "Bearer %s", SecretName: "example-key"})
	spec := types.GrantSpec{Kind: types.GrantAPIKey, Scope: scope, RequiresApproval: false}
	gid := seedGrant(db, runID, spec)

	minted, err := b.MintForGrant(context.Background(), callerFor(runID), gid)
	if err != nil {
		t.Fatalf("auto-mint api_key: %v", err)
	}
	if minted.Token != "" {
		t.Fatal("api_key mint must NOT return a token (secret never leaves broker)")
	}
	if minted.Injection == nil || minted.Injection.SecretName != "example-key" {
		t.Fatalf("expected injection rule referencing secret name, got %+v", minted.Injection)
	}
	if minted.Injection.Host != "api.example.com" {
		t.Fatalf("injection host = %q", minted.Injection.Host)
	}
	// D29: the auto-mint success audit rides the tx too (not the post-commit
	// recorder), so the record commits with the mint.
	mints := db.mintAudits()
	if len(mints) != 1 || mints[0].outcome != "success" || !mints[0].preCommit {
		t.Fatalf("expected 1 successful in-tx credential.mint, got %+v", mints)
	}
	if got := au.byAction("credential.mint"); len(got) != 0 {
		t.Fatalf("success mint must not also go through the post-commit recorder: %+v", got)
	}
}

// mintOnApproval mirrors the removed production wrapper of the same shape:
// run-scoped synthesized claims (the approval FSM's caller shape) with a Nil
// approval hint. These tests exercise b.mint's chokepoint invariants —
// exactly-once, fail-closed, namespace resolution — through exactly that
// shape, so the shape lives on here.
func mintOnApproval(b *Broker, ctx context.Context, runID, grantID uuid.UUID, sub string) (Minted, error) {
	caller := &identity.Claims{RunID: runID, SPIFFEID: spiffeForRun(defaultTrustDomain, runID), Sub: sub}
	return b.mint(ctx, caller, grantID, uuid.Nil)
}

func TestMintOnApproval_HappyPath(t *testing.T) {
	b, db, _, _ := newTestBroker(t)
	runID := uuid.New()
	spec := githubGrantSpec(t, true)
	gid := seedGrant(db, runID, spec)
	aid := seedApproval(db, runID, gid, spec.Scope, types.ApprovalApproved)

	minted, err := mintOnApproval(b, context.Background(), runID, gid, "")
	if err != nil {
		t.Fatalf("mintOnApproval: %v", err)
	}
	if db.approvals[aid].mintedJTI != minted.JTI {
		t.Fatal("mintOnApproval did not write minted_jti in tx")
	}
}

// TestMintOnApproval_RequiresApproval_NoApprovalRow_FailsClosed proves the
// in-tx chokepoint self-check: mintOnApproval (Nil approval hint) on a grant
// whose spec RequiresApproval but which has NO approval row must NOT auto-mint —
// it fails closed with ErrNotApproved and never calls the minter. Without the
// grantSpec.RequiresApproval guard the mint's `if row.hasApproval` block is
// skipped and the credential is minted with no approval ever seen.
func TestMintOnApproval_RequiresApproval_NoApprovalRow_FailsClosed(t *testing.T) {
	b, db, au, gh := newTestBroker(t)
	runID := uuid.New()
	spec := githubGrantSpec(t, true) // RequiresApproval = true
	gid := seedGrant(db, runID, spec)
	// Deliberately seed NO approval row.

	_, err := mintOnApproval(b, context.Background(), runID, gid, "")
	if !errors.Is(err, ErrNotApproved) {
		t.Fatalf("want ErrNotApproved, got %v", err)
	}
	if gh.Calls != 0 {
		t.Fatalf("github minter called %d times, want 0 (no approval must not mint)", gh.Calls)
	}
	mints := au.byAction("credential.mint")
	if len(mints) != 1 || mints[0].Outcome != "denied" {
		t.Fatalf("expected 1 denied credential.mint, got %+v", mints)
	}
}

func TestRevokeRun_EmitsRevokeAudit(t *testing.T) {
	b, db, au, _ := newTestBroker(t)
	runID := uuid.New()
	spec := githubGrantSpec(t, true)
	gid := seedGrant(db, runID, spec)
	seedApproval(db, runID, gid, spec.Scope, types.ApprovalApproved)
	if _, err := b.MintForGrant(gateCtx(runID), callerFor(runID), gid); err != nil {
		t.Fatalf("mint: %v", err)
	}

	if err := b.RevokeRun(context.Background(), runID); err != nil {
		t.Fatalf("RevokeRun: %v", err)
	}
	revokes := au.byAction("credential.revoke")
	if len(revokes) != 1 {
		t.Fatalf("expected 1 credential.revoke, got %d", len(revokes))
	}
	if revokes[0].ActorType != types.ActorSystem {
		t.Fatalf("revoke actor_type = %s, want system", revokes[0].ActorType)
	}
}

func TestClampGitHubPermissions(t *testing.T) {
	// Requesting admin contents is clamped to write; out-of-ceiling perms dropped.
	got := clampGitHubPermissions(map[string]string{
		"contents":       "admin",
		"pull_requests":  "write",
		"administration": "write", // outside ceiling -> dropped
		"workflows":      "write", // outside ceiling -> dropped
	})
	want := map[string]string{"contents": "write", "pull_requests": "write", "metadata": "read"}
	if len(got) != len(want) {
		t.Fatalf("clamped perms = %v, want %v", got, want)
	}
	for k, v := range want {
		if got[k] != v {
			t.Fatalf("clamped[%s] = %q, want %q", k, got[k], v)
		}
	}
}

func TestTTLFor_ClampsToMax(t *testing.T) {
	if d := ttlFor(types.GrantSpec{TTLSeconds: 0}); d != defaultMaxTTL {
		t.Fatalf("zero ttl -> %v, want %v", d, defaultMaxTTL)
	}
	if d := ttlFor(types.GrantSpec{TTLSeconds: 99999}); d != defaultMaxTTL {
		t.Fatalf("over-max ttl -> %v, want clamp %v", d, defaultMaxTTL)
	}
	if d := ttlFor(types.GrantSpec{TTLSeconds: 300}); d != 5*time.Minute {
		t.Fatalf("narrow ttl -> %v, want 5m", d)
	}
}

func TestJSONScopeEqual_OrderInsensitive(t *testing.T) {
	a := json.RawMessage(`{"repos":["a","b"],"permissions":{"contents":"write","pull_requests":"write"}}`)
	b := json.RawMessage(`{"permissions":{"pull_requests":"write","contents":"write"},"repos":["a","b"]}`)
	if !jsonScopeEqual(a, b) {
		t.Fatal("expected key-order-insensitive equality")
	}
	c := json.RawMessage(`{"repos":["a"],"permissions":{"contents":"write"}}`)
	if jsonScopeEqual(a, c) {
		t.Fatal("different scopes must not be equal")
	}
}

// TestMintForGrant_EmptyRepoScopeFails pins that a github_token grant naming NO
// repo cannot mint. GitHub installation tokens are per-installation and the
// owner is derived from the first repo, so githubMinter refuses an empty list
// before it ever dials — and FakeGitHubMinter now reproduces that precondition,
// which is what lets a test see it at all. Until it did, every caller that
// synthesized `"repos": []` (workspace scan/verify/record clone grants) looked
// healthy here and 502'd at the proxy's git-broker route in production.
func TestMintForGrant_EmptyRepoScopeFails(t *testing.T) {
	b, db, _, gh := newTestBroker(t)
	runID := uuid.New()
	scope, _ := json.Marshal(githubScope{
		Repos:       []string{},
		Permissions: map[string]string{"contents": "read"},
	})
	gid := seedGrant(db, runID, types.GrantSpec{Kind: types.GrantGitHubToken, Scope: scope, TTLSeconds: 600})

	if _, err := b.MintForGrant(context.Background(), callerFor(runID), gid); err == nil {
		t.Fatal("a github_token grant scoped to NO repo must fail the mint, not hand out an unscoped token")
	}
	if gh.Calls != 1 {
		t.Fatalf("minter calls = %d, want 1 — the guard belongs in the minter (where production has it), not in the caller", gh.Calls)
	}
}

// TestMint_AuditRidesTxAtomicWithJTI: the credential.mint success row must be
// written inside the mint tx — atomically with the minted_jti single-use burn — not
// on a separate connection after commit, where a crash in the window between commit
// and that write would burn the approval with no audit row and nothing delivered.
//
// In-tx, the success row rides the tx (preCommit) and au holds none; post-commit,
// db.mintAudits() is empty and au holds the success event.
func TestMint_AuditRidesTxAtomicWithJTI(t *testing.T) {
	b, db, au, _ := newTestBroker(t)
	runID := uuid.New()
	spec := githubGrantSpec(t, true)
	gid := seedGrant(db, runID, spec)
	aid := seedApproval(db, runID, gid, spec.Scope, types.ApprovalApproved)

	minted, err := b.MintForGrant(gateCtx(runID), callerFor(runID), gid)
	if err != nil {
		t.Fatalf("MintForGrant: %v", err)
	}

	rows := db.mintAudits()
	if len(rows) != 1 || rows[0].outcome != "success" {
		t.Fatalf("want 1 in-tx success mint audit, got %+v", rows)
	}
	if !rows[0].preCommit {
		t.Fatal("mint audit was written AFTER commit — not atomic with the minted_jti burn (D29)")
	}
	// The chain-lock wait is bounded ON THIS TX. SET LOCAL binds nothing outside
	// a transaction, so a bound issued anywhere else would look identical in the
	// code and do nothing at run time: an unbounded wait here holds a
	// half-finished mint open, with its grant and approval row locks.
	if !db.lockTimeoutSet {
		t.Error("the mint tx took the audit chain lock without bounding the wait first (db.AuditChainLockTimeout)")
	}
	if db.approvals[aid].mintedJTI != minted.JTI {
		t.Fatalf("minted_jti not written in the same tx")
	}
	if got := au.byAction("credential.mint"); len(got) != 0 {
		t.Fatalf("success mint must not double-write through the post-commit recorder: %+v", got)
	}
}

// TestRevokeRun_ErrorArms pins the two arms measured at count=0 in the
// coverage profile (RevokeRun's MintedCredentials error and its audit.Record
// failure). They are the arms that decide what the KILL CASCADE does when
// something under it is broken, so "untested" is the wrong state for them:
//
//   - an unreadable mint list must PROPAGATE, not be reported as a clean
//     cascade over zero credentials. The caller is the kill switch; a nil error
//     tells it every minted credential was accounted for.
//   - a failing audit sink must NOT abort the loop. The revoke rows are
//     best-effort by design (LogWriteFailure, not a return), and one wedged sink
//     must not cost the remaining credentials their rows.
func TestRevokeRun_ErrorArms(t *testing.T) {
	t.Run("an unreadable mint list propagates", func(t *testing.T) {
		b, db, au, _ := newTestBroker(t)
		db.mintedErr = errors.New("store: connection reset by peer")
		if err := b.RevokeRun(context.Background(), uuid.New()); err == nil {
			t.Fatal("RevokeRun with an unreadable mint list returned nil — the kill switch would read that as a complete cascade")
		}
		if n := len(au.byAction("credential.revoke")); n != 0 {
			t.Errorf("credential.revoke rows = %d, want 0", n)
		}
	})

	t.Run("a failing audit sink does not abort the cascade", func(t *testing.T) {
		b, db, au, _ := newTestBroker(t)
		runID := uuid.New()
		for range 3 {
			gid := seedGrant(db, runID, githubGrantSpec(t, false))
			if _, err := b.MintForGrant(context.Background(), callerFor(runID), gid); err != nil {
				t.Fatalf("MintForGrant: %v", err)
			}
		}
		minted, err := db.MintedCredentials(context.Background(), runID)
		if err != nil || len(minted) != 3 {
			t.Fatalf("MintedCredentials = %d rows, err=%v; want 3", len(minted), err)
		}
		au.failAction, au.failErr = "credential.revoke", errors.New("audit sink: no space left on device")
		if err := b.RevokeRun(context.Background(), runID); err != nil {
			t.Fatalf("RevokeRun with a failing sink = %v, want nil (revoke rows are best-effort)", err)
		}
		au.mu.Lock()
		attempted := au.failed
		au.mu.Unlock()
		if attempted != 3 {
			t.Errorf("revoke rows attempted past the first sink failure = %d, want 3 — one wedged sink must not cost the remaining credentials their rows", attempted)
		}
		// And with the sink healthy again the same cascade lands every row.
		au.failAction, au.failErr = "", nil
		if err := b.RevokeRun(context.Background(), runID); err != nil {
			t.Fatalf("RevokeRun: %v", err)
		}
		if n := len(au.byAction("credential.revoke")); n != 3 {
			t.Errorf("credential.revoke rows = %d, want 3 — the cascade must cover every minted credential", n)
		}
	})
}

// ---- the raise gate and the credential approval table ------------

// revivedRun is a run that revived once: generation 2 is current and its start is confirmed. The proxy that
// presents fakeRunJTI is the live one (no generation names the token, and it is the run's token_jti).
func revivedRun() *fakeRun {
	return &fakeRun{
		gens:       []types.PolicyGeneration{{Generation: 1, Digest: "d1"}, {Generation: 2, Digest: "d2"}},
		startState: string(types.ProxyStartEnforced), anyStart: true, tokenJTI: fakeRunJTI,
	}
}

// editedRun is a run whose egress was edited in place: generation 2 is current, its marker is the edit's, and
// the proxy that presents fakeRunJTI is the live one.
func editedRun() *fakeRun {
	return &fakeRun{
		gens: []types.PolicyGeneration{
			{Generation: 1, Digest: "d1", TokenIDs: []string{fakeRunJTI}},
			{Generation: 2, Digest: "d2", TokenIDs: []string{types.InPlaceEditMarkerPrefix + "a"}},
		},
		startState: string(types.ProxyStartEnforced), anyStart: true, tokenJTI: fakeRunJTI,
	}
}

// fakeGatedGrant seeds a gated github grant of runID and returns it with its spec.
func fakeGatedGrant(t *testing.T, db *fakeDB, runID uuid.UUID) (uuid.UUID, types.GrantSpec) {
	t.Helper()
	spec := githubGrantSpec(t, true)
	return seedGrant(db, runID, spec), spec
}

// stampOf returns the stamp the broker wrote on the newest credential row of the grant.
func stampOf(t *testing.T, db *fakeDB, grantID uuid.UUID) types.ApprovalPolicyStamp {
	t.Helper()
	var newest *fakeApproval
	for _, a := range db.approvals {
		if a.grantID == grantID && (newest == nil || a.seq > newest.seq) {
			newest = a
		}
	}
	if newest == nil {
		t.Fatal("no approval row")
	}
	return types.ApprovalPolicyStamp{Generation: newest.policyGen, Digest: newest.policyDigest, MCPServer: newest.policyMCP}
}

func TestEnsureApproval_StampsTheRaiseAndTakesLocksInOrder(t *testing.T) {
	b, db, _, _ := newTestBroker(t)
	runID := uuid.New()
	gid, spec := fakeGatedGrant(t, db, runID)

	ap, err := b.ensureApproval(gateCtx(runID), gid, runID, spec)
	if err != nil || ap.State != types.ApprovalPending {
		t.Fatalf("ensureApproval = %+v, %v; want a PENDING row", ap, err)
	}
	if got, want := stampOf(t, db, gid), (types.ApprovalPolicyStamp{Generation: 1, Digest: "d1"}); got != want {
		t.Fatalf("stamp = %+v, want %+v (the run's one generation)", got, want)
	}
	// The gate reads the run row, then the two start reads, before approvals are touched.
	want := []string{"run", "start", "starts-any", "approvals", "mcp-grants", "insert", "approvals"}
	if got := db.stmtOrder(); strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("statements = %v, want %v", got, want)
	}
}

func TestEnsureApproval_BudgetLockComesFirst(t *testing.T) {
	notify.SetActive(&notify.Config{}, nil) // on, with no channel: the plain insert path
	t.Cleanup(func() { notify.SetActive(nil, nil) })
	b, db, _, _ := newTestBroker(t)
	runID := uuid.New()
	gid, spec := fakeGatedGrant(t, db, runID)

	if _, err := b.ensureApproval(gateCtx(runID), gid, runID, spec); err != nil {
		t.Fatalf("ensureApproval: %v", err)
	}
	// The budget lock, then the run row, then approvals; the insert takes the (re-entrant) lock again.
	want := []string{"budget-lock", "run", "start", "starts-any", "approvals", "mcp-grants", "budget-lock", "insert", "approvals"}
	if got := db.stmtOrder(); strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("statements = %v, want %v", got, want)
	}
}

// TestEnsureApproval_GateRefusals: a raiser the gate cannot name gets ErrApprovalPolicyUnknown, with no row and no
// read of approvals. None of these rows depends on decision 9.
func TestEnsureApproval_GateRefusals(t *testing.T) {
	runOf := func(state string, anyStart bool) *fakeRun {
		return &fakeRun{startState: state, anyStart: anyStart, tokenJTI: fakeRunJTI}
	}
	revived := func(mod func(r *fakeRun)) *fakeRun {
		r := revivedRun()
		mod(r)
		return r
	}
	other := uuid.New()
	for _, c := range []struct {
		name string
		ctx  func(runID uuid.UUID) context.Context
		run  *fakeRun
		mcp  []fakeMCPRow
	}{
		{name: "no token", ctx: func(uuid.UUID) context.Context { return context.Background() }},
		{name: "a token of another run", ctx: func(uuid.UUID) context.Context { return audit.WithPolicyToken(context.Background(), other, fakeRunJTI) }},
		{name: "an MCP key and no token", ctx: func(uuid.UUID) context.Context { return audit.WithMCPSandbox(context.Background(), "files") }},
		{name: "an MCP key and a token of another run", ctx: func(uuid.UUID) context.Context {
			return audit.WithMCPSandbox(audit.WithPolicyToken(context.Background(), other, fakeRunJTI), "files")
		}},
		{name: "a start still pending", ctx: gateCtx, run: runOf("pending", true)},
		{name: "a start that failed", ctx: gateCtx, run: runOf("failed", true)},
		{name: "a start that was superseded", ctx: gateCtx, run: runOf("superseded", true)},
		{name: "a start that was abandoned", ctx: gateCtx, run: runOf("abandoned", true)},
		{name: "no start for the current generation while the run has others", ctx: gateCtx, run: runOf("", true)},
		{name: "a legacy revive: two generations, unconfirmed", ctx: gateCtx, run: revived(func(r *fakeRun) { r.startState = "unconfirmed" })},
		{name: "a legacy revive: two generations, no start at all", ctx: gateCtx, run: revived(func(r *fakeRun) { r.startState, r.anyStart = "", false })},
		{name: "an outgoing proxy after a revive", ctx: gateCtx, run: revived(func(r *fakeRun) {
			r.tokenJTI = "jti-the-new-proxy"
			r.gens[0].TokenIDs = []string{fakeRunJTI}
		})},
		{name: "a token no generation names and the run does not hold", ctx: gateCtx, run: revived(func(r *fakeRun) { r.tokenJTI = "jti-another" })},
		{name: "an in-place edit's marker as the token", ctx: func(runID uuid.UUID) context.Context {
			return audit.WithPolicyToken(context.Background(), runID, types.InPlaceEditMarkerPrefix+"1")
		}, run: revivedRun()},
		{name: "an MCP key with no sandbox row", ctx: mcpCtx("files"), mcp: []fakeMCPRow{}},
	} {
		t.Run(c.name, func(t *testing.T) {
			b, db, _, _ := newTestBroker(t)
			runID := uuid.New()
			gid, spec := fakeGatedGrant(t, db, runID)
			if c.run != nil {
				db.runs[runID] = c.run
			}
			if c.mcp != nil {
				db.mcp["files"] = c.mcp
			}
			_, err := b.ensureApproval(c.ctx(runID), gid, runID, spec)
			if !errors.Is(err, types.ErrApprovalPolicyUnknown) {
				t.Fatalf("err = %v, want ErrApprovalPolicyUnknown", err)
			}
			if len(db.approvals) != 0 {
				t.Fatalf("a refused raise wrote %d rows", len(db.approvals))
			}
			for _, s := range db.stmtOrder() {
				if s == "approvals" || s == "insert" || s == "close" {
					t.Fatalf("a refused raise reached %q; statements = %v", s, db.stmtOrder())
				}
			}
		})
	}
}

// mcpCtx is the context of an MCP server's proxy: the run's claims (its token) and the server's key.
func mcpCtx(key string) func(runID uuid.UUID) context.Context {
	return func(runID uuid.UUID) context.Context { return audit.WithMCPSandbox(gateCtx(runID), key) }
}

// TestEnsureApproval_UnconfirmedStartFollowsDecision9: a run with one generation whose start Wardyn cannot
// confirm (a legacy start, or none recorded before starts existed) is stamped under option (ii) and refused
// under (i). The test reads the owner's constant, so a flip to (i) keeps it right.
func TestEnsureApproval_UnconfirmedStartFollowsDecision9(t *testing.T) {
	for name, run := range map[string]*fakeRun{
		"a legacy start":                    {startState: "unconfirmed", anyStart: true, tokenJTI: fakeRunJTI},
		"no start recorded for the run":     {startState: "", anyStart: false, tokenJTI: fakeRunJTI},
		"the enforced start (both options)": {startState: "enforced", anyStart: true, tokenJTI: fakeRunJTI},
	} {
		t.Run(name, func(t *testing.T) {
			b, db, _, _ := newTestBroker(t)
			runID := uuid.New()
			gid, spec := fakeGatedGrant(t, db, runID)
			db.runs[runID] = run
			wantStamped := types.StampAssignedUnconfirmed || run.startState == "enforced"
			ap, err := b.ensureApproval(gateCtx(runID), gid, runID, spec)
			if wantStamped {
				if err != nil || ap.State != types.ApprovalPending || stampOf(t, db, gid).Generation != 1 {
					t.Fatalf("ensureApproval = %+v, %v; want a PENDING row stamped generation 1", ap, err)
				}
				return
			}
			if !errors.Is(err, types.ErrApprovalPolicyUnknown) || len(db.approvals) != 0 {
				t.Fatalf("ensureApproval = %v with %d rows; want ErrApprovalPolicyUnknown and none", err, len(db.approvals))
			}
		})
	}
}

// credentialRows seeds a grant's rows oldest first: each is {state, decided_by, reason}.
type credentialRow struct {
	state             types.ApprovalState
	decidedBy, reason string
}

// TestMintForGrant_CredentialApprovalTable is the credential approval table over the broker's fake querier, end to end.
func TestMintForGrant_CredentialApprovalTable(t *testing.T) {
	const (
		pending = "pending"
		denied  = "denied"
		minted  = "minted"
	)
	for _, c := range []struct {
		name      string
		run       *fakeRun // nil: the fake's one-generation run
		rows      []credentialRow
		want      string
		wantRows  int  // approvals rows after the mint call
		wantClose bool // an approval.cancel row, and the seeded PENDING row CANCELLED policy_changed
	}{
		{name: "none: a fresh PENDING, stamped", want: pending, wantRows: 1},
		{name: "PENDING, current", rows: []credentialRow{{state: types.ApprovalPending}}, want: pending, wantRows: 1},
		{name: "PENDING, stale: closed, then a fresh PENDING", run: revivedRun(),
			rows: []credentialRow{{state: types.ApprovalPending}}, want: pending, wantRows: 2, wantClose: true},
		{name: "CANCELLED by a run end: denied", rows: []credentialRow{{state: types.ApprovalCancelled, decidedBy: "system", reason: "run_killed"}},
			want: denied, wantRows: 1},
		{name: "CANCELLED policy_changed alone (the retry): a fresh PENDING",
			rows: []credentialRow{{state: types.ApprovalCancelled, decidedBy: "system", reason: "policy_changed"}}, want: pending, wantRows: 2},
		{name: "DENIED: denied", rows: []credentialRow{{state: types.ApprovalDenied, decidedBy: "alice", reason: "no"}}, want: denied, wantRows: 1},
		{name: "DENIED under a newer policy_changed cancel: denied",
			rows: []credentialRow{
				{state: types.ApprovalDenied, decidedBy: "alice", reason: "no"},
				{state: types.ApprovalCancelled, decidedBy: "system", reason: "policy_changed"},
			}, want: denied, wantRows: 2},
		{name: "a person's CANCELLED with the same reason is not the system's close",
			rows: []credentialRow{{state: types.ApprovalCancelled, decidedBy: "alice", reason: "policy_changed"}}, want: denied, wantRows: 1},
		{name: "APPROVED: mint", rows: []credentialRow{{state: types.ApprovalApproved}}, want: minted, wantRows: 1},
		{name: "APPROVED, then the run revived: mint", run: revivedRun(),
			rows: []credentialRow{{state: types.ApprovalApproved}}, want: minted, wantRows: 1},
		{name: "EXPIRED: a fresh PENDING", rows: []credentialRow{{state: types.ApprovalExpired}}, want: pending, wantRows: 2},
	} {
		t.Run(c.name, func(t *testing.T) {
			b, db, _, _ := newTestBroker(t)
			runID := uuid.New()
			gid, spec := fakeGatedGrant(t, db, runID)
			if c.run != nil {
				db.runs[runID] = c.run
			}
			var seeded []uuid.UUID
			for _, r := range c.rows {
				id := seedApproval(db, runID, gid, spec.Scope, r.state)
				db.approvals[id].decidedBy, db.approvals[id].reason = r.decidedBy, r.reason
				seeded = append(seeded, id)
			}
			_, err := b.MintForGrant(gateCtx(runID), callerFor(runID), gid)
			var pend ErrApprovalPending
			var den ErrApprovalDenied
			var got string
			switch {
			case err == nil:
				got = minted
			case errors.As(err, &pend):
				got = pending
			case errors.As(err, &den):
				got = denied
			default:
				t.Fatalf("MintForGrant: %v", err)
			}
			if got != c.want {
				t.Fatalf("result = %s (%v), want %s", got, err, c.want)
			}
			if len(db.approvals) != c.wantRows {
				t.Fatalf("approvals rows = %d, want %d", len(db.approvals), c.wantRows)
			}
			cancels := db.auditEvents("approval.cancel")
			if !c.wantClose {
				if len(cancels) != 0 {
					t.Fatalf("approval.cancel rows = %d, want 0", len(cancels))
				}
				return
			}
			old := db.approvals[seeded[0]]
			if old.state != types.ApprovalCancelled || old.decidedBy != "system" || old.reason != "policy_changed" {
				t.Fatalf("the stale row = %+v, want CANCELLED by the system for policy_changed", old)
			}
			if got, want := stampOf(t, db, gid), (types.ApprovalPolicyStamp{Generation: 2, Digest: "d2"}); got != want {
				t.Fatalf("the fresh row's stamp = %+v, want %+v", got, want)
			}
			if pend.ApprovalID == seeded[0] || pend.ApprovalID == uuid.Nil {
				t.Fatalf("the pending id = %s; want the fresh row's, not the closed %s", pend.ApprovalID, seeded[0])
			}
			assertPolicyCancelRow(t, cancels, runID, seeded[0])
		})
	}
}

// assertPolicyCancelRow checks that cancels holds exactly the one approval.cancel row of a credential approval's close.
func assertPolicyCancelRow(t *testing.T, cancels []types.AuditEvent, runID, approvalID uuid.UUID) {
	t.Helper()
	if len(cancels) != 1 {
		t.Fatalf("approval.cancel rows = %d, want exactly 1", len(cancels))
	}
	var d struct {
		ApprovalID string         `json:"approval_id"`
		RunID      string         `json:"run_id"`
		Reason     string         `json:"reason"`
		Count      int            `json:"count"`
		ByKind     map[string]int `json:"by_kind"`
	}
	if err := json.Unmarshal(cancels[0].Data, &d); err != nil {
		t.Fatalf("approval.cancel data: %v", err)
	}
	if d.ApprovalID != approvalID.String() || d.RunID != runID.String() || d.Reason != "policy_changed" || d.Count != 1 || d.ByKind["credential"] != 1 {
		t.Fatalf("approval.cancel data = %+v, want the closed row, reason policy_changed, count 1, by_kind credential 1", d)
	}
	if cancels[0].ActorType != types.ActorSystem || cancels[0].Outcome != "success" {
		t.Fatalf("approval.cancel actor/outcome = %s/%s", cancels[0].ActorType, cancels[0].Outcome)
	}
}

// TestMintForGrant_RetryAfterPolicyChange: the run revives between two mints. The second request closes the
// stale row, raises a fresh one under the new generation, and a third finds that one current, closing nothing.
func TestMintForGrant_RetryAfterPolicyChange(t *testing.T) {
	b, db, _, _ := newTestBroker(t)
	runID := uuid.New()
	gid, _ := fakeGatedGrant(t, db, runID)
	ids := make([]uuid.UUID, 0, 3)
	for i := range 3 {
		if i == 1 {
			db.runs[runID] = revivedRun() // the policy changes between the first and second request
		}
		var pend ErrApprovalPending
		if _, err := b.MintForGrant(gateCtx(runID), callerFor(runID), gid); !errors.As(err, &pend) {
			t.Fatalf("mint %d: %v, want pending", i, err)
		}
		ids = append(ids, pend.ApprovalID)
	}
	if ids[0] == ids[1] || ids[1] != ids[2] {
		t.Fatalf("pending ids = %v; want a new one after the change, then the same one again", ids)
	}
	assertPolicyCancelRow(t, db.auditEvents("approval.cancel"), runID, ids[0])
	if len(db.approvals) != 2 {
		t.Fatalf("approvals rows = %d, want 2", len(db.approvals))
	}
}

// TestEnsureApproval_MCPArm: an MCP server's proxy raises under its sandbox's own sealed digest, and only on a
// ready row whose control-plane token is the presenting one. The MCP key decides before the run's token does.
func TestEnsureApproval_MCPArm(t *testing.T) {
	ready := fakeMCPRow{state: "ready", digest: "mcp-d1", jti: fakeRunJTI}
	with := func(f func(r *fakeMCPRow)) fakeMCPRow { r := ready; f(&r); return r }
	for _, c := range []struct {
		name string
		rows []fakeMCPRow
		want types.ApprovalPolicyStamp // zero: refused
	}{
		{name: "ready, a digest, the presenting jti", rows: []fakeMCPRow{ready}, want: types.ApprovalPolicyStamp{Digest: "mcp-d1", MCPServer: "files"}},
		{name: "starting", rows: []fakeMCPRow{with(func(r *fakeMCPRow) { r.state = "starting" })}},
		{name: "restarting", rows: []fakeMCPRow{with(func(r *fakeMCPRow) { r.state = "restarting" })}},
		{name: "failed", rows: []fakeMCPRow{with(func(r *fakeMCPRow) { r.state = "failed" })}},
		{name: "stopped", rows: []fakeMCPRow{with(func(r *fakeMCPRow) { r.state = "stopped" })}},
		{name: "no digest", rows: []fakeMCPRow{with(func(r *fakeMCPRow) { r.digest = "" })}},
		{name: "the previous token (a renewed instance)", rows: []fakeMCPRow{with(func(r *fakeMCPRow) { r.jti = "jti-the-new-instance" })}},
		{name: "no row", rows: []fakeMCPRow{}},
		{name: "two rows, one not ready", rows: []fakeMCPRow{ready, with(func(r *fakeMCPRow) { r.state = "restarting" })}},
		{name: "two rows, two digests", rows: []fakeMCPRow{ready, with(func(r *fakeMCPRow) { r.digest = "mcp-d2" })}},
	} {
		t.Run(c.name, func(t *testing.T) {
			b, db, _, _ := newTestBroker(t)
			runID := uuid.New()
			gid, spec := fakeGatedGrant(t, db, runID)
			db.mcp["files"] = slices.Clone(c.rows)
			for i := range db.mcp["files"] {
				db.mcp["files"][i].grants = []uuid.UUID{gid} // the server holds the grant
			}
			// The run's own state would refuse a run-proxy raise; the MCP key must not look at it.
			db.runs[runID] = &fakeRun{startState: "failed", anyStart: true, tokenJTI: "jti-unrelated"}
			ap, err := b.ensureApproval(mcpCtx("files")(runID), gid, runID, spec)
			if c.want == (types.ApprovalPolicyStamp{}) {
				if !errors.Is(err, types.ErrApprovalPolicyUnknown) || len(db.approvals) != 0 {
					t.Fatalf("ensureApproval = %v with %d rows; want ErrApprovalPolicyUnknown and none", err, len(db.approvals))
				}
				return
			}
			if err != nil || ap.State != types.ApprovalPending {
				t.Fatalf("ensureApproval = %+v, %v; want a PENDING row", ap, err)
			}
			if got := stampOf(t, db, gid); got != c.want {
				t.Fatalf("stamp = %+v, want %+v", got, c.want)
			}
		})
	}
}

// TestEnsureApproval_MCPRowGoesStaleWithItsSandboxDigest: a PENDING row stamped under an MCP server's earlier
// digest is closed when the server's sealed policy changed, and the raise stamps the new digest.
func TestEnsureApproval_MCPRowGoesStaleWithItsSandboxDigest(t *testing.T) {
	b, db, _, _ := newTestBroker(t)
	runID := uuid.New()
	gid, spec := fakeGatedGrant(t, db, runID)
	db.mcp["files"] = []fakeMCPRow{{state: "ready", digest: "mcp-d1", jti: fakeRunJTI, grants: []uuid.UUID{gid}}}
	stale := seedApproval(db, runID, gid, spec.Scope, types.ApprovalPending)
	db.approvals[stale].policyGen, db.approvals[stale].policyDigest, db.approvals[stale].policyMCP = 0, "mcp-d0", "files"

	var pend ErrApprovalPending
	if _, err := b.MintForGrant(mcpCtx("files")(runID), callerFor(runID), gid); !errors.As(err, &pend) {
		t.Fatalf("mint: %v, want pending", err)
	}
	if got, want := stampOf(t, db, gid), (types.ApprovalPolicyStamp{Digest: "mcp-d1", MCPServer: "files"}); got != want {
		t.Fatalf("stamp = %+v, want %+v", got, want)
	}
	if a := db.approvals[stale]; a.state != types.ApprovalCancelled || a.reason != "policy_changed" {
		t.Fatalf("the stale MCP row = %+v, want CANCELLED policy_changed", a)
	}
	assertPolicyCancelRow(t, db.auditEvents("approval.cancel"), runID, stale)
}

// resultOf names what a mint's error means for a credential approval.
func resultOf(t *testing.T, err error) (kind string, pending ErrApprovalPending) {
	t.Helper()
	var den ErrApprovalDenied
	switch {
	case err == nil:
		return "minted", pending
	case errors.As(err, &pending):
		return "pending", pending
	case errors.As(err, &den):
		return "denied", pending
	case errors.Is(err, types.ErrApprovalPolicyUnknown):
		return "unknown", pending
	}
	t.Fatalf("MintForGrant: %v", err)
	return "", pending
}

// hasStmt reports whether the fake saw a statement labelled l.
func hasStmt(db *fakeDB, l string) bool { return slices.Contains(db.stmtOrder(), l) }

// TestEnsureApproval_FailedCloseRereadsTheWinner: the live read takes no row lock, so a close that changes
// nothing means another writer moved the row first. The broker judges the row again before it replaces anything:
// a terminal cancel or a denial that won is kept, one an old close uncovered is kept, and a row that turned
// current is returned as it is. A replacement is raised only when the old state is proven supersedable.
func TestEnsureApproval_FailedCloseRereadsTheWinner(t *testing.T) {
	type rowSeed struct {
		state             types.ApprovalState
		decidedBy, reason string
	}
	moved := func(db *fakeDB, id uuid.UUID, to rowSeed) func() {
		return func() {
			a := db.approvals[id]
			a.state, a.decidedBy, a.reason = to.state, to.decidedBy, to.reason
		}
	}
	for _, c := range []struct {
		name       string
		older      *rowSeed // a row older than the stale PENDING one
		race       func(db *fakeDB, runID, stale uuid.UUID) func()
		want       string
		wantRows   int
		wantInsert bool
		wantCancel int // approval.cancel rows this call wrote
	}{
		{name: "a terminal cancel wins the race", want: "denied", wantRows: 1,
			race: func(db *fakeDB, _, stale uuid.UUID) func() {
				return moved(db, stale, rowSeed{types.ApprovalCancelled, "system", "run_killed"})
			}},
		{name: "a person's denial wins the race", want: "denied", wantRows: 1,
			race: func(db *fakeDB, _, stale uuid.UUID) func() {
				return moved(db, stale, rowSeed{types.ApprovalDenied, "alice", "no"})
			}},
		{name: "another writer's policy close wins, an older denial behind it", want: "denied", wantRows: 2,
			older: &rowSeed{types.ApprovalDenied, "alice", "no"},
			race: func(db *fakeDB, _, stale uuid.UUID) func() {
				return moved(db, stale, rowSeed{types.ApprovalCancelled, "system", "policy_changed"})
			}},
		{name: "another writer's policy close wins, nothing behind it: raised again", want: "pending", wantRows: 2, wantInsert: true,
			race: func(db *fakeDB, _, stale uuid.UUID) func() {
				return moved(db, stale, rowSeed{types.ApprovalCancelled, "system", "policy_changed"})
			}},
		{name: "the row turned current between the read and the close", want: "pending", wantRows: 1,
			race: func(db *fakeDB, runID, _ uuid.UUID) func() { return func() { delete(db.runs, runID) } }},
		{name: "our close wins, an older denial behind it", want: "denied", wantRows: 2, wantCancel: 1,
			older: &rowSeed{types.ApprovalDenied, "alice", "no"}},
		{name: "our close wins, an older run-end cancel behind it", want: "denied", wantRows: 2, wantCancel: 1,
			older: &rowSeed{types.ApprovalCancelled, "system", "run_killed"}},
		{name: "our close wins, nothing behind it: raised again", want: "pending", wantRows: 2, wantInsert: true, wantCancel: 1},
	} {
		t.Run(c.name, func(t *testing.T) {
			b, db, _, _ := newTestBroker(t)
			runID := uuid.New()
			gid, spec := fakeGatedGrant(t, db, runID)
			db.runs[runID] = revivedRun()
			if c.older != nil {
				id := seedApproval(db, runID, gid, spec.Scope, c.older.state)
				db.approvals[id].decidedBy, db.approvals[id].reason = c.older.decidedBy, c.older.reason
			}
			stale := seedApproval(db, runID, gid, spec.Scope, types.ApprovalPending)
			if c.race != nil {
				db.beforeClose = c.race(db, runID, stale)
			}
			_, err := b.MintForGrant(gateCtx(runID), callerFor(runID), gid)
			if got, _ := resultOf(t, err); got != c.want {
				t.Fatalf("result = %s (%v), want %s", got, err, c.want)
			}
			if len(db.approvals) != c.wantRows || hasStmt(db, "insert") != c.wantInsert {
				t.Fatalf("approvals rows = %d (want %d), insert = %v (want %v)", len(db.approvals), c.wantRows, hasStmt(db, "insert"), c.wantInsert)
			}
			if n := len(db.auditEvents("approval.cancel")); n != c.wantCancel {
				t.Fatalf("approval.cancel rows = %d, want %d", n, c.wantCancel)
			}
		})
	}
}

// legacyRow makes the approval a row raised before the stamp existed.
func legacyRow(db *fakeDB, id uuid.UUID) {
	a := db.approvals[id]
	a.policyGen, a.policyDigest, a.policyMCP = 0, "", ""
}

// TestEnsureApproval_LegacyPendingRow: a PENDING credential row raised before the stamp has no generation,
// digest or MCP key, and its scope is the grant's own, so nothing on the row names its subject. The run's proxy
// closes it as before. An MCP raiser closes it only when the sandbox's stored grant ids assign it the grant, and
// then raises under its own subject. Any other MCP raiser gets no row and no id.
func TestEnsureApproval_LegacyPendingRow(t *testing.T) {
	ready := func(grants ...uuid.UUID) []fakeMCPRow {
		return []fakeMCPRow{{state: "ready", digest: "mcp-d1", jti: fakeRunJTI, grants: grants}}
	}
	for _, c := range []struct {
		name       string
		ctx        func(runID uuid.UUID) context.Context
		owns       bool // the server's sandbox row stores the grant
		want       string
		wantStamp  types.ApprovalPolicyStamp
		wantClosed bool
	}{
		{name: "the run's proxy", ctx: gateCtx, want: "pending", wantStamp: types.ApprovalPolicyStamp{Generation: 1, Digest: "d1"}, wantClosed: true},
		{name: "the owning MCP server", ctx: mcpCtx("files"), owns: true, want: "pending",
			wantStamp: types.ApprovalPolicyStamp{Digest: "mcp-d1", MCPServer: "files"}, wantClosed: true},
		{name: "the run's proxy, the grant held by a sandbox", ctx: gateCtx, owns: true, want: "unknown"},
		{name: "an MCP server the grant is not assigned to", ctx: mcpCtx("files"), want: "unknown"},
	} {
		t.Run(c.name, func(t *testing.T) {
			b, db, _, _ := newTestBroker(t)
			runID := uuid.New()
			gid, spec := fakeGatedGrant(t, db, runID)
			legacy := seedApproval(db, runID, gid, spec.Scope, types.ApprovalPending)
			legacyRow(db, legacy)
			if c.owns {
				db.mcp["files"] = ready(gid)
			} else {
				db.mcp["files"] = ready(uuid.New()) // it holds some other grant
			}
			_, err := b.MintForGrant(c.ctx(runID), callerFor(runID), gid)
			got, pend := resultOf(t, err)
			if got != c.want {
				t.Fatalf("result = %s (%v), want %s", got, err, c.want)
			}
			if !c.wantClosed {
				if a := db.approvals[legacy]; a.state != types.ApprovalPending || len(db.approvals) != 1 || len(db.auditEvents("approval.cancel")) != 0 {
					t.Fatalf("a refused raiser changed state: row %+v, %d rows, %d cancel rows", a, len(db.approvals), len(db.auditEvents("approval.cancel")))
				}
				return
			}
			if pend.ApprovalID == legacy || pend.ApprovalID == uuid.Nil {
				t.Fatalf("pending id = %s: the legacy row's id came back, or none", pend.ApprovalID)
			}
			if a := db.approvals[legacy]; a.state != types.ApprovalCancelled || a.decidedBy != "system" || a.reason != "policy_changed" {
				t.Fatalf("the legacy row = %+v, want CANCELLED by the system for policy_changed", a)
			}
			if got := stampOf(t, db, gid); got != c.wantStamp {
				t.Fatalf("stamp = %+v, want %+v", got, c.wantStamp)
			}
			assertPolicyCancelRow(t, db.auditEvents("approval.cancel"), runID, legacy)
		})
	}
}

// TestEnsureApproval_StaleConflictingWinner: the raise finds no row, but a concurrent raiser takes the grant's
// one PENDING slot first, and its row is stale. The broker never returns that row's id unverified: it closes a
// winner it may close and raises again, and refuses when the winner belongs to another subject.
func TestEnsureApproval_StaleConflictingWinner(t *testing.T) {
	winner := func(db *fakeDB, runID, gid uuid.UUID, spec types.GrantSpec, mod func(a *fakeApproval)) (func(), *uuid.UUID) {
		id := uuid.New()
		return func() {
			db.nextSeq++
			a := &fakeApproval{id: id, runID: runID, grantID: gid, kind: "credential", scope: spec.Scope,
				state: types.ApprovalPending, seq: db.nextSeq, policyGen: 1, policyDigest: "d1"}
			mod(a)
			db.approvals[id] = a
		}, &id
	}
	t.Run("a stale winner of the raiser's own subject is closed, then the raise lands", func(t *testing.T) {
		b, db, _, _ := newTestBroker(t)
		runID := uuid.New()
		gid, spec := fakeGatedGrant(t, db, runID)
		db.runs[runID] = revivedRun()
		hook, id := winner(db, runID, gid, spec, func(*fakeApproval) {})
		db.beforeInsert = hook
		_, err := b.MintForGrant(gateCtx(runID), callerFor(runID), gid)
		got, pend := resultOf(t, err)
		if got != "pending" || pend.ApprovalID == *id || len(db.approvals) != 2 {
			t.Fatalf("result = %s, pending id %s (the winner's %s), %d rows; want a fresh pending row beside the closed winner", got, pend.ApprovalID, *id, len(db.approvals))
		}
		if got, want := stampOf(t, db, gid), (types.ApprovalPolicyStamp{Generation: 2, Digest: "d2"}); got != want {
			t.Fatalf("stamp = %+v, want %+v", got, want)
		}
		assertPolicyCancelRow(t, db.auditEvents("approval.cancel"), runID, *id)
	})
	t.Run("a stale winner of another subject is neither returned nor closed", func(t *testing.T) {
		b, db, _, _ := newTestBroker(t)
		runID := uuid.New()
		gid, spec := fakeGatedGrant(t, db, runID)
		hook, id := winner(db, runID, gid, spec, func(a *fakeApproval) { a.policyGen, a.policyDigest, a.policyMCP = 0, "mcp-d0", "other" })
		db.beforeInsert = hook
		_, err := b.MintForGrant(gateCtx(runID), callerFor(runID), gid)
		if got, pend := resultOf(t, err); got != "unknown" || pend.ApprovalID != uuid.Nil {
			t.Fatalf("result = %s (%v); want ErrApprovalPolicyUnknown and no id", got, err)
		}
		if a := db.approvals[*id]; a.state != types.ApprovalPending || len(db.auditEvents("approval.cancel")) != 0 {
			t.Fatalf("the other subject's row = %+v, cancel rows %d; want it untouched", a, len(db.auditEvents("approval.cancel")))
		}
	})
	t.Run("a stale winner of the raiser's own subject that turns terminal is kept", func(t *testing.T) {
		b, db, _, _ := newTestBroker(t)
		runID := uuid.New()
		gid, spec := fakeGatedGrant(t, db, runID)
		db.runs[runID] = revivedRun()
		hook, id := winner(db, runID, gid, spec, func(*fakeApproval) {})
		db.beforeInsert = hook
		db.beforeClose = func() {
			a := db.approvals[*id]
			a.state, a.decidedBy, a.reason = types.ApprovalCancelled, "system", "run_killed"
		}
		_, err := b.MintForGrant(gateCtx(runID), callerFor(runID), gid)
		if got, _ := resultOf(t, err); got != "denied" || len(db.approvals) != 1 {
			t.Fatalf("result = %s (%v), %d rows; want denied and no new row", got, err, len(db.approvals))
		}
	})
}

// mcpStamped stamps the row as an MCP server's, current under the fake sandbox digest.
func mcpStamped(a *fakeApproval, key string) {
	a.policyGen, a.policyDigest, a.policyMCP = 0, "mcp-d1", key
}

// holdingSandbox is a ready sandbox row of the fake run that stores the grant.
func holdingSandbox(gid uuid.UUID) []fakeMCPRow {
	return []fakeMCPRow{{state: "ready", digest: "mcp-d1", jti: fakeRunJTI, grants: []uuid.UUID{gid}}}
}

// TestEnsureApproval_CurrentPendingRowOfAnotherSubject: a PENDING row that is current for its own subject is
// returned only to that subject. Each raiser here owns the grant (the run's proxy when no sandbox holds it, the
// MCP server `files` when its sandbox row stores it), and the stored row's subject varies on its own. The raiser
// gets no id when the row names another subject, whether it reads the row or loses the insert to it. Denial of a
// wrong subject for lack of the grant is TestEnsureApproval_GrantSubject's.
func TestEnsureApproval_CurrentPendingRowOfAnotherSubject(t *testing.T) {
	for _, c := range []struct {
		name  string
		ctx   func(runID uuid.UUID) context.Context
		files bool                  // the grant is stored on the `files` sandbox row (the raiser is that server)
		row   func(a *fakeApproval) // the stored row's stamp; nil: the run's proxy's, current
		want  string
	}{
		{name: "the run's proxy meets its own row", ctx: gateCtx, want: "pending"},
		{name: "the run's proxy meets an MCP server's row", ctx: gateCtx, row: func(a *fakeApproval) { mcpStamped(a, "files") }, want: "unknown"},
		{name: "the run's proxy meets another server's row", ctx: gateCtx, row: func(a *fakeApproval) { mcpStamped(a, "other") }, want: "unknown"},
		{name: "an MCP server meets its own row", ctx: mcpCtx("files"), files: true, row: func(a *fakeApproval) { mcpStamped(a, "files") }, want: "pending"},
		{name: "an MCP server meets the run proxy's row", ctx: mcpCtx("files"), files: true, want: "unknown"},
		{name: "an MCP server meets another server's row", ctx: mcpCtx("files"), files: true, row: func(a *fakeApproval) { mcpStamped(a, "other") }, want: "unknown"},
	} {
		row := func(a *fakeApproval) {
			if c.row != nil {
				c.row(a)
			}
		}
		setup := func(db *fakeDB, gid uuid.UUID) {
			if c.files {
				db.mcp["files"] = holdingSandbox(gid)
			}
		}
		t.Run("read: "+c.name, func(t *testing.T) {
			b, db, _, _ := newTestBroker(t)
			runID := uuid.New()
			gid, spec := fakeGatedGrant(t, db, runID)
			setup(db, gid)
			existing := seedApproval(db, runID, gid, spec.Scope, types.ApprovalPending)
			row(db.approvals[existing])
			_, err := b.MintForGrant(c.ctx(runID), callerFor(runID), gid)
			got, pend := resultOf(t, err)
			if got != c.want || (c.want == "pending") != (pend.ApprovalID == existing) {
				t.Fatalf("result = %s, id %s (the row's %s), want %s", got, pend.ApprovalID, existing, c.want)
			}
			if hasStmt(db, "insert") || len(db.approvals) != 1 || len(db.auditEvents("approval.cancel")) != 0 || db.approvals[existing].state != types.ApprovalPending {
				t.Fatalf("the row or its neighbours changed: %d rows, %d cancel rows, statements %v", len(db.approvals), len(db.auditEvents("approval.cancel")), db.stmtOrder())
			}
		})
		t.Run("insert conflict: "+c.name, func(t *testing.T) {
			b, db, _, _ := newTestBroker(t)
			runID := uuid.New()
			gid, spec := fakeGatedGrant(t, db, runID)
			setup(db, gid)
			winner, hookRan := uuid.New(), false
			db.beforeInsert = func() {
				hookRan = true
				db.nextSeq++
				a := &fakeApproval{id: winner, runID: runID, grantID: gid, kind: "credential", scope: spec.Scope,
					state: types.ApprovalPending, seq: db.nextSeq, policyGen: 1, policyDigest: "d1"}
				row(a)
				db.approvals[winner] = a
			}
			_, err := b.MintForGrant(c.ctx(runID), callerFor(runID), gid)
			if !hookRan || !hasStmt(db, "insert") {
				t.Fatalf("the raise never reached the insert (hook ran: %v, statements %v): the conflict was not exercised", hookRan, db.stmtOrder())
			}
			got, pend := resultOf(t, err)
			if got != c.want || (c.want == "pending") != (pend.ApprovalID == winner) {
				t.Fatalf("result = %s, id %s (the winner's %s), want %s", got, pend.ApprovalID, winner, c.want)
			}
			if len(db.approvals) != 1 || len(db.auditEvents("approval.cancel")) != 0 {
				t.Fatalf("%d rows, %d cancel rows; want the winner alone, untouched", len(db.approvals), len(db.auditEvents("approval.cancel")))
			}
		})
	}
	t.Run("a denial is kept for another subject", func(t *testing.T) {
		b, db, _, _ := newTestBroker(t)
		runID := uuid.New()
		gid, spec := fakeGatedGrant(t, db, runID)
		denied := seedApproval(db, runID, gid, spec.Scope, types.ApprovalDenied)
		mcpStamped(db.approvals[denied], "other")
		_, err := b.MintForGrant(mcpCtx("files")(runID), callerFor(runID), gid)
		if got, _ := resultOf(t, err); got != "denied" {
			t.Fatalf("result = %s (%v), want denied", got, err)
		}
	})
}

// TestEnsureApproval_ApprovedRowSubject: a stamped APPROVED row names its subject (policy_mcp_server, empty for
// the run's proxy), which must be the verified raiser's, besides the raiser owning the grant. A wholly unstamped
// APPROVED row has no subject, so grant ownership alone decides. A same-subject row of an older digest passes.
// Every refusal is ErrApprovalPolicyUnknown with no token call and no single-use burn.
func TestEnsureApproval_ApprovedRowSubject(t *testing.T) {
	for _, c := range []struct {
		name  string
		ctx   func(runID uuid.UUID) context.Context
		files bool                  // the raiser is `files` and its sandbox row stores the grant
		row   func(a *fakeApproval) // nil: the run proxy's (generation 1)
		want  string
	}{
		{name: "the owning MCP server meets a run-stamped APPROVED row", ctx: mcpCtx("files"), files: true, want: "unknown"},
		{name: "the run's proxy meets an MCP-stamped APPROVED row", ctx: gateCtx, row: func(a *fakeApproval) { mcpStamped(a, "files") }, want: "unknown"},
		{name: "the owning MCP server meets another server's APPROVED row", ctx: mcpCtx("files"), files: true, row: func(a *fakeApproval) { mcpStamped(a, "other") }, want: "unknown"},
		{name: "the run's proxy meets its own APPROVED row", ctx: gateCtx, want: "minted"},
		{name: "the owning MCP server meets its own APPROVED row", ctx: mcpCtx("files"), files: true, row: func(a *fakeApproval) { mcpStamped(a, "files") }, want: "minted"},
		{name: "the owning MCP server meets its own APPROVED row of an older digest", ctx: mcpCtx("files"), files: true,
			row: func(a *fakeApproval) { mcpStamped(a, "files"); a.policyDigest = "mcp-d0" }, want: "minted"},
		{name: "the run's proxy meets a wholly unstamped APPROVED row", ctx: gateCtx,
			row: func(a *fakeApproval) { a.policyGen, a.policyDigest, a.policyMCP = 0, "", "" }, want: "minted"},
		{name: "the owning MCP server meets a wholly unstamped APPROVED row", ctx: mcpCtx("files"), files: true,
			row: func(a *fakeApproval) { a.policyGen, a.policyDigest, a.policyMCP = 0, "", "" }, want: "minted"},
	} {
		t.Run(c.name, func(t *testing.T) {
			b, db, _, gh := newTestBroker(t)
			runID := uuid.New()
			gid, spec := fakeGatedGrant(t, db, runID)
			if c.files {
				db.mcp["files"] = holdingSandbox(gid)
			}
			id := seedApproval(db, runID, gid, spec.Scope, types.ApprovalApproved)
			if c.row != nil {
				c.row(db.approvals[id])
			}
			_, err := b.MintForGrant(c.ctx(runID), callerFor(runID), gid)
			if got, _ := resultOf(t, err); got != c.want {
				t.Fatalf("result = %s (%v), want %s", got, err, c.want)
			}
			burned := db.approvals[id].mintedJTI != ""
			if c.want == "unknown" && (burned || gh.Calls != 0 || len(db.mintAudits()) != 0 || len(db.auditEvents("approval.cancel")) != 0 || len(db.approvals) != 1) {
				t.Fatalf("a refused raiser minted or wrote: burned %v, %d token calls, %d mint rows", burned, gh.Calls, len(db.mintAudits()))
			}
			if c.want == "minted" && (!burned || gh.Calls != 1) {
				t.Fatalf("burned %v, %d token calls; want one mint and its burn", burned, gh.Calls)
			}
		})
	}
}

// TestEnsureApproval_GrantSubject: a credential grant belongs to one subject, the MCP server whose sandbox row
// stores it (run_mcp_sandboxes.grant_ids), or the run's proxy when no sandbox of the run holds it. Any other
// raiser gets ErrApprovalPolicyUnknown before anything positive: no raise, no INSERT, no mint, no single-use
// burn. A same-subject approval survives a generation change, and a refusal is decisive for every raiser.
func TestEnsureApproval_GrantSubject(t *testing.T) {
	holds := func(gid uuid.UUID, key string) map[string][]fakeMCPRow {
		return map[string][]fakeMCPRow{key: {{state: "ready", digest: "mcp-d1", jti: fakeRunJTI, grants: []uuid.UUID{gid}}}}
	}
	type seed struct {
		state types.ApprovalState
		mcp   string // the stamp's MCP key; "" is the run's proxy's (generation 1)
	}
	approved := &seed{state: types.ApprovalApproved}
	for _, c := range []struct {
		name   string
		ctx    func(runID uuid.UUID) context.Context
		heldBy string // the server whose sandbox row stores the grant; "" none
		run    *fakeRun
		row    *seed
		want   string
	}{
		// the wrong subject
		{name: "the run's proxy, the grant held by an MCP server, no row", ctx: gateCtx, heldBy: "files", want: "unknown"},
		{name: "the run's proxy, the grant held by an MCP server, APPROVED", ctx: gateCtx, heldBy: "files", row: approved, want: "unknown"},
		{name: "the run's proxy, the grant held by an MCP server, PENDING", ctx: gateCtx, heldBy: "files", row: &seed{state: types.ApprovalPending}, want: "unknown"},
		{name: "an MCP server, the grant held by another server, no row", ctx: mcpCtx("files"), heldBy: "other", want: "unknown"},
		{name: "an MCP server, the grant held by another server, APPROVED", ctx: mcpCtx("files"), heldBy: "other", row: approved, want: "unknown"},
		{name: "an MCP server, the grant held by no server, no row", ctx: mcpCtx("files"), want: "unknown"},
		{name: "an MCP server, the grant held by no server, APPROVED", ctx: mcpCtx("files"), row: approved, want: "unknown"},
		// the grant's own subject
		{name: "the run's proxy, no sandbox holds the grant, no row", ctx: gateCtx, want: "pending"},
		{name: "the run's proxy, no sandbox holds the grant, APPROVED", ctx: gateCtx, row: approved, want: "minted"},
		{name: "the run's proxy, APPROVED before a revive", ctx: gateCtx, run: revivedRun(), row: approved, want: "minted"},
		{name: "the holding MCP server, no row", ctx: mcpCtx("files"), heldBy: "files", want: "pending"},
		{name: "the holding MCP server, APPROVED", ctx: mcpCtx("files"), heldBy: "files", row: &seed{state: types.ApprovalApproved, mcp: "files"}, want: "minted"},
		{name: "the holding MCP server, APPROVED under an earlier digest", ctx: mcpCtx("files"), heldBy: "files",
			row: &seed{state: types.ApprovalApproved, mcp: "files-old"}, want: "minted"},
		// a refusal is decisive for every raiser
		{name: "the wrong subject meets a DENIED row", ctx: gateCtx, heldBy: "files", row: &seed{state: types.ApprovalDenied}, want: "denied"},
		{name: "the wrong subject meets a run-end CANCELLED row", ctx: mcpCtx("files"), row: &seed{state: types.ApprovalCancelled}, want: "denied"},
	} {
		t.Run(c.name, func(t *testing.T) {
			b, db, _, gh := newTestBroker(t)
			runID := uuid.New()
			gid, spec := fakeGatedGrant(t, db, runID)
			if c.heldBy != "" {
				db.mcp = holds(gid, c.heldBy)
			}
			if c.heldBy != "files" && c.ctx != nil {
				// the MCP caller's own sandbox row exists and is ready, holding some other grant
				if _, ok := db.mcp["files"]; !ok {
					db.mcp["files"] = []fakeMCPRow{{state: "ready", digest: "mcp-d1", jti: fakeRunJTI, grants: []uuid.UUID{uuid.New()}}}
				}
			}
			if c.run != nil {
				db.runs[runID] = c.run
			}
			var existing uuid.UUID
			if c.row != nil {
				existing = seedApproval(db, runID, gid, spec.Scope, c.row.state)
				if c.row.state == types.ApprovalCancelled {
					db.approvals[existing].decidedBy, db.approvals[existing].reason = "system", "run_killed"
				}
				if c.row.mcp != "" { // stamped under that server's digest; "files-old" is no longer current
					a := db.approvals[existing]
					a.policyGen, a.policyDigest, a.policyMCP = 0, "mcp-d1", "files"
					if c.row.mcp == "files-old" {
						a.policyDigest = "mcp-d0"
					}
				}
			}
			rowsBefore := len(db.approvals)
			_, err := b.MintForGrant(c.ctx(runID), callerFor(runID), gid)
			if got, _ := resultOf(t, err); got != c.want {
				t.Fatalf("result = %s (%v), want %s", got, err, c.want)
			}
			switch c.want {
			case "unknown":
				if len(db.approvals) != rowsBefore || hasStmt(db, "insert") || hasStmt(db, "close") {
					t.Fatalf("a refused raiser wrote: %d rows (was %d), statements %v", len(db.approvals), rowsBefore, db.stmtOrder())
				}
				if gh.Calls != 0 || len(db.mintAudits()) != 0 || len(db.auditEvents("approval.cancel")) != 0 {
					t.Fatalf("a refused raiser minted or cancelled: %d token calls, %d mint rows, %d cancel rows", gh.Calls, len(db.mintAudits()), len(db.auditEvents("approval.cancel")))
				}
				if c.row != nil && db.approvals[existing].mintedJTI != "" {
					t.Fatalf("the single-use burn was written: %q", db.approvals[existing].mintedJTI)
				}
			case "minted":
				if gh.Calls != 1 || db.approvals[existing].mintedJTI == "" {
					t.Fatalf("token calls = %d, minted_jti = %q; want one mint and its burn", gh.Calls, db.approvals[existing].mintedJTI)
				}
			}
		})
	}
}
